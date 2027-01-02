// An in-memory host for unit-testing an extension, as protocol/sdk/sdktest
// is for Go. testHost serves an Extension over a pair of in-memory streams,
// as the daemon would, initializes it, and answers the extension-to-host
// methods from memory: KV with versions and conflicts, event.accept and
// ingress.deliver, the state.* reads of seeded scopes, Work and Events,
// secrets from options, artifacts and wait.progress. A test then calls into
// the extension (configure, operation, route, samples, reconcile, webhook,
// trigger, task, check, validate, a secret scheme's serve, store and
// delete, a credential verifier's verify, a container provider's
// container_provider.* methods, a resource provider's provider.* methods
// with the provider.owner_status and site.run they call back, a sandbox
// provider's plan and adopt, a tunnel provider's tunnel.run with the URLs
// it publishes, an exporter's telemetry.export, telemetry.metrics,
// telemetry.sink, a run environment's run.environment checked as the host
// checks it, and call for any other method) and inspects what it wrote
// (kv, events, artifacts, progress, captured). The
// container provider checks (checkContainerProvider, checkContainerPlacer,
// checkContainerForwarder, checkContainerForwardDelivery) hold a provider to the contract the Go
// conformance suite does, the forward's served under a CA of its own, and
// checkResourceProvider, checkSandboxProvider and checkTunnelProvider to
// the contract the host's adapters rely on.
//
// It is not the host: causal depth and rate limits, timers, Work control and
// config.* are not served (they answer unsupported). Nothing here reads a
// real clock, the network or the operator's config: the clock is a
// TestClock the test moves, fixed at testStart until it does.

import { createHash, randomBytes } from "node:crypto";
import type { BackupChunk, BackupFile, BackupStored } from "./backup.ts";
import { PassThrough } from "node:stream";
import {
  ConfigError,
  Code,
  CredentialRefusal,
  OperationError,
  ProtocolError,
  SecretRefusal,
} from "./errors.ts";
import { ContainerLabel, type Extension } from "./extension.ts";
import type { ResourceOwnerStatus } from "./resources.ts";
import { checkPublicURL } from "./tunnel.ts";
import { type RunLayer, appliedEnv, checkRunFiles } from "./telemetry.ts";
import { type Candidate, candidateOf } from "./setup.ts";
import {
  type TestConfig,
  TestConfigService,
  type TestSetupOptions,
  type TestSetupRecord,
  TestSetupSession,
} from "./setuptest.ts";
import {
  type Persist,
  type TestExecutor,
  testExecutor,
} from "./executortest.ts";
import { base64, ownsUnder, toBytes, type Value } from "./host.ts";
import { Conn, MaxChunkBytes } from "./jsonrpc.ts";
import { type Infer, type Type, isRecord, matches, t } from "./schema.ts";
import {
  type AcceptedEvent,
  ArtifactReadParams,
  type ArtifactRef,
  FileSchema,
  type ToolbeltFile,
  BackupFilesResult,
  BackupStoredResult,
  BackupListResult,
  BackupReadResult,
  type Authority,
  type CheckRunResult,
  type ConfigEntry,
  ConfigureResult,
  ContainerCreated,
  ContainerForward,
  ContainerList,
  type ContainerPin,
  ContainerPlan,
  type ContainerRef,
  ContainerState,
  type ContainerUse,
  EmitCommit,
  EmitPlan,
  type Event,
  EventAcceptParams,
  ExecutorKnownParams,
  ExecutionAnsweredParams,
  PersistRecoveryParams,
  OwnerStatusParams,
  type Payload,
  ProviderStepParams,
  ProviderMakeResult,
  ProviderReachResult,
  ProviderReadResult,
  ProviderUnsavedResult,
  type Resource,
  ResourceAcquireParams,
  ResourceReport,
  ResourceResult,
  ResourceSweepReport,
  RunEnvironmentResult,
  ConfigCandidateResult,
  SetupRunResult,
  type TelemetryEvent,
  type Metric,
  type Span,
  type TelemetryRecord,
  type ResourceUnsaved,
  ResourceVersion,
  SandboxPlan,
  SiteRunParams,
  SiteStoreRunParams,
  TunnelURLParams,
  ValidateResult,
  ResourceLookupParams,
  IngressDeliverParams,
  KVCommitParams,
  type Opened,
  KVGetParams,
  KVListParams,
  type LeaseRef,
  OperationResult,
  type PendingInput,
  Placement,
  PushResult,
  type ResourceOwner,
  type HoldStatus,
  type RetryStatus,
  type StartDelay,
  type Route,
  RouteDecision,
  type RouteInput,
  RouteSample,
  type SandboxLaunch,
  type SandboxNeeds,
  LaunchParams,
  SandboxAdoptParams,
  ContainerAdoptParams,
  ContainerReattachParams,
  type SandboxPaths,
  type Scan,
  type Scope,
  CredentialVerifyResult,
  SecretDeleteResult,
  SecretResolveParams,
  SecretKeepParams,
  SecretKeptParams,
  SecretUnresolvedParams,
  SignIn,
  SignInListResult,
  SignInStartResult,
  SecretServeResult,
  SecretStoreResult,
  type SiteCommand,
  SiteResult,
  StoreResult,
  Snapshot,
  type SourceDecl,
  StateParams,
  WaitPlan,
  WebhookHandleResult,
  AddressListResult,
  AddressRevealResult,
  ChoiceListResult,
  type DeliveryAddress,
  type Work,
  type WorksPage,
  type ActionTarget,
  type Annotation,
  type ConnectionEntry,
  ProbeRunResult,
  ViewRenderResult,
  WorkActResult,
  WorkActionsResult,
  WorkAnnotateResult,
  WorkRequestsResult,
  type ActionOffer,
  ActionListParams,
  ActionSubmitParams,
  DependencyFilterResult,
  EventRenderOwnedParams,
  EventDescribeResult,
  EventDescription,
  EventRenderResult,
  type Key,
  OperationGateResult,
  RecurrenceNextResult,
  type RequestOffer,
  RequestListParams,
  ScopeAuthorizeParams,
  TargetResolveParams,
  TargetResolveResult,
  type Timer,
  TimerArmParams,
  TimerCancelParams,
  WorkAdmitResult,
  WorkCancelParams,
  WorkErasedResult,
  WorkSettleHoldParams,
} from "./wire.ts";
import type { ActionCaller, Panel, RequestInfo } from "./actions.ts";
import type { TestActionProvider } from "./actiontest.ts";

/** The test clock's start (sdktest.Start, conformance.NewClock's start). */
export const testStart = "2026-10-24T12:00:00.000Z";

/** The host's clock. It moves only when the test moves it. */
export class TestClock {
  #ms: number;

  constructor(start: string | Date = testStart) {
    this.#ms = new Date(start).getTime();
  }

  /** The clock's time, as an RFC 3339 string. */
  now(): string {
    return new Date(this.#ms).toISOString();
  }

  /** Moves the clock on by ms milliseconds. */
  advance(ms: number): void {
    this.#ms += ms;
  }

  /** Sets the clock to a time. */
  set(at: string | Date): void {
    this.#ms = new Date(at).getTime();
  }
}

export interface TestHostOptions {
  clock?: TestClock;
  /** Scopes configured for the extension (configure's entries add theirs). */
  scopes?: string[];
  /** Seeded Work; its scope is configured. */
  works?: Work[];
  /** Seeded accepted Events, in order, each in a scope. */
  events?: { scopeId: string; event: Event }[];
  /** Input routed to a Work that no attempt has read yet, by Work ID. */
  pending?: Record<string, PendingInput[]>;
  /** What follows a Work's latest failed attempt, by Work ID. */
  retries?: Record<string, RetryStatus>;
  /** What keeps a Work from starting, by Work ID. */
  holds?: Record<string, HoldStatus>;
  /** Why ready Work that nothing holds hasn't started, by Work ID. */
  startDelays?: Record<string, StartDelay>;
  /** The attempts' leases that are held: a kv.commit naming another is lease_lost. */
  leases?: LeaseRef[];
  /** Drop a kv.commit's lease unread, as a host that predates it does. */
  ignoreLeases?: boolean;
  /** Secret values an entry may resolve, by scope. */
  secrets?: Record<string, Record<string, string>>;
  /** Secret values of a connection in a scope. */
  connectionSecrets?: {
    scopeId: string;
    connection: string;
    values: Record<string, string>;
  }[];
  /** Secret values a binding in a scope selects, for a binding of one of the extension's executors. */
  bindingSecrets?: {
    scopeId: string;
    binding: string;
    values: Record<string, string>;
  }[];
  /** Bindings one of the extension's routes binds in a scope, with the secrets of their runs that don't resolve (secret.unresolved); any other binding is refused. */
  unresolvedBindingSecrets?: {
    scopeId: string;
    binding: string;
    secrets: { name: string; code: string }[];
  }[];
  /** Stored secrets that are somebody else's, which Host.keepSecret is refused. */
  takenSecrets?: string[];
  /** Seeded KV values. */
  kv?: { namespace: string; key: string; value: Value }[];
  /** The KV layout the host has recorded (default 0). */
  kvVersion?: number;
  /** The operator's config file's directory given at initialize (default none). */
  configDir?: string;
  /** The private state directory given at initialize (default "/sdktest/state"). */
  stateDir?: string;
  /** The authority operation calls carry; unset fields are defaulted. */
  authority?: Partial<Authority>;
  /** The state directories of the extension's container provider types, by type, given at initialize. */
  containerDirs?: Record<string, string>;
  /** The host's container label given at initialize (default "sdktest-host" when the extension declares containers). */
  containerHost?: string;
  /** The host's former container labels given at initialize. */
  containerFormerHosts?: string[];
  /** The state directories of the extension's executors, by name, given at initialize (default <stateDir>/executors/<name>). */
  executorDirs?: Record<string, string>;
  /** The state directories of the extension's resource provider types, by type, given at initialize (default <stateDir>/resources/<type>). */
  resourceDirs?: Record<string, string>;
  /** Answers a run's resource.acquire and resource.lookup, as the binding's resource provider would. */
  resources?: {
    acquire?: (p: Infer<typeof ResourceAcquireParams>) => Resource;
    lookup?: (ref: string) => Resource;
  };
  /**
   * Answers a run's sandbox.plan and sandbox.adopt, as the binding's
   * sandbox provider bound by the host would. A run whose request doesn't
   * set context.sandbox is refused, as the host refuses it.
   */
  sandbox?: TestSandboxBroker;
  /** Answers a run's container.launch, adopt and reattach, as the binding's container provider bound by the host would; only for a run whose request sets context.container. */
  container?: TestContainerBroker;
  /**
   * The sites a resource provider declared with sites may run commands at,
   * by ID: an acquisition given one runs there under its call, and
   * site.run naming one without a call reaches it as the host's resolver
   * would.
   */
  sites?: Record<string, TestSite>;
  /** The stores of those sites that have one, by the site's ID: only an acquisition at one runs commands there. */
  stores?: Record<string, TestStore>;
  /**
   * The configuration the host's config service holds (config.*, for an
   * extension with the config.read permission). Without it config.* is
   * refused, as a host with no configuration yet refuses it.
   */
  config?: TestConfig;
  /**
   * Answers wait.target as the extensions that resolve a kind would:
   * the key and types that end the target, or undefined for none. Without
   * it wait.target is refused as unsupported.
   */
  waitTargets?: (
    scopeId: string,
    kind: string,
    name: string,
  ) => { key: Key; types: string[] } | undefined;
  /**
   * Answers scope.authorize as the operator's authorization would:
   * undefined allows, a string is the reason it doesn't. Without it
   * scope.authorize is refused as unsupported.
   */
  authorize?: (kind: string, from: string, to: string) => string | undefined;
  /** Answers event.render_owned as the extension owning the Event's family would; undefined leaves it unrendered. */
  renderOwned?: (event: Event) => string | undefined;
  /**
   * The action providers action.list, request.list and action.submit
   * reach, for an extension with the action.submit permission. submit
   * answers the Event the action records (accepted in the call's scope,
   * with delivery ID "<extension>/<key>" unless it sets one, so a retry
   * with the same key adds nothing) and the provider's message, or throws
   * OperationError to refuse.
   */
  actions?: TestActions;
}

/** The action providers a test host's action.* calls reach (TestHostOptions.actions). */
export interface TestActions {
  offers?: (scopeId: string, workId: string) => ActionOffer[];
  requests?: (scopeId: string, workId: string) => RequestOffer[];
  submit?: (call: TestActionSubmit) => { event: Event; message?: string };
}

/** An action.submit as the provider sees it: the caller is {kind: the extension's name, id}. */
export interface TestActionSubmit {
  scopeId: string;
  workId: string;
  provider: string;
  action: string;
  input: string;
  caller: { kind: string; id: string };
  key: string;
}

/** A timer the extension armed (host.armTimer), as the test host holds it. */
export interface TestTimer {
  scopeId: string;
  timer: Timer;
  kind: string;
  spec: unknown;
}

/** What one firing of a recurring timer did (TestHost.fireTimer). */
export interface TestFiring {
  /** The occurrence accepted, if the recurrence answered one. */
  occurrence?: AcceptedEvent;
  /** The timer re-armed, if the recurrence answered a next one; else the timer is gone. */
  next?: Timer;
}

/** What an operation returned: a handler's output, a wait's plan, an emission's Event and commit output. */
export interface OperationOut {
  /** The output's data (a handler's, a wait plan's, or an emission's commit's). */
  output: unknown;
  wait?: WaitPlan;
  event?: AcceptedEvent;
  /** False when an emission's once matched one already accepted. */
  added?: boolean;
}

export interface WebhookCall {
  method?: string;
  query?: string;
  headers?: Record<string, string | string[]>;
  body?: Value;
  /** The host's receipt time (default now). */
  receivedAt?: string;
  forwardId?: string;
}

export interface WebhookOut {
  status: number;
  headers: Record<string, string[]>;
  body: Uint8Array;
}

/** A secret scheme reached over the wire (TestHost.secretProvider). */
export interface TestSecretProvider {
  serve(reference: string): Promise<string>;
  store(
    name: string,
    value: string,
    o?: { owner?: string; config?: unknown },
  ): Promise<string>;
  delete(reference: string, o?: { owner?: string }): Promise<void>;
}

/** A credential verifier reached over the wire, under one trusted issuer (TestHost.credentialVerifier). */
export interface TestCredentialVerifier {
  /**
   * One credential.verify: who the credential names, or a
   * CredentialRefusal when the verifier refused it or failed, as the host
   * answers 401 either way.
   */
  verify(token: string): Promise<{
    subject: string;
    name?: string;
    groups: string[];
    expiresAt: Date;
  }>;
}

/**
 * A backup destination under one configured target, reached over the wire
 * as the host reaches it (TestHost.backupDestination).
 */
export interface TestBackupDestination {
  /**
   * Puts one file as the host does: in chunks of at most MaxChunkBytes
   * under a fresh upload ID, the last one final. If body fails, or ends
   * before file.size, the upload is aborted and put rejects.
   */
  put(
    bundle: string,
    file: BackupFile,
    body: Uint8Array | AsyncIterable<Uint8Array>,
  ): Promise<void>;
  list(): Promise<string[]>;
  files(bundle: string): Promise<BackupFile[]>;
  /** One backup_destination.read, its length capped at MaxChunkBytes as the host caps it. */
  read(
    bundle: string,
    path: string,
    offset: number,
    length: number,
  ): Promise<BackupChunk>;
  /** Whether the type is declared prunable (manifest prune), so stored and delete reach it. */
  readonly prunes: boolean;
  /** backup_destination.stored: every name the target holds files under. */
  stored(): Promise<BackupStored[]>;
  /** backup_destination.delete: removes one file. */
  delete(bundle: string, path: string): Promise<void>;
}

/** Reads exactly n bytes from it, or fewer at its end. */
async function readUpTo(
  it: AsyncIterator<Uint8Array>,
  held: { rest: Uint8Array },
  n: number,
): Promise<Uint8Array> {
  const out = new Uint8Array(n);
  let got = 0;
  while (got < n) {
    if (held.rest.length === 0) {
      const r = await it.next();
      if (r.done) break;
      held.rest = r.value;
      continue;
    }
    const take = Math.min(n - got, held.rest.length);
    out.set(held.rest.subarray(0, take), got);
    held.rest = held.rest.subarray(take);
    got += take;
  }
  return out.subarray(0, got);
}

/** One committed artifact. */
export interface TestArtifact {
  ref: ArtifactRef;
  mediaType: string;
  data: Uint8Array;
}

/** A KV value's version: a digest of its content, as sdktest.Version. */
export function kvVersion(value: Uint8Array): string {
  return createHash("sha256").update(value).digest("hex").slice(0, 32);
}

function digest(s: string): string {
  return createHash("sha256").update(s).digest("hex").slice(0, 32);
}

function unauthorized(message: string): ProtocolError {
  return new ProtocolError(Code.Unauthorized, message);
}

function invalid(message: string): ProtocolError {
  return new ProtocolError(Code.Invalid, message);
}

/** Decodes a request's params, refusing malformed ones as the host does. */
function params<S extends Type<unknown>>(schema: S, raw: unknown): Infer<S> {
  const p = raw ?? {};
  if (!matches(schema, p)) throw invalid("malformed params");
  return p;
}

/** Decodes an extension's answer, failing the test's call when it is malformed. */
function result<S extends Type<unknown>>(
  schema: S,
  method: string,
  raw: unknown,
): Infer<S> {
  if (!matches(schema, raw))
    throw new ProtocolError(
      Code.Invalid,
      `malformed ${method} result: ${JSON.stringify(raw)}`,
    );
  return raw;
}

function bytes(b64: string | null | undefined): Uint8Array {
  return b64 ? new Uint8Array(Buffer.from(b64, "base64")) : new Uint8Array();
}

/**
 * Serves ext on an in-memory host and initializes it. Close it when the
 * test ends (in an after hook), so the served connection ends.
 */
export async function testHost(
  ext: Extension,
  o: TestHostOptions = {},
): Promise<TestHost> {
  const h = new TestHost(ext, o);
  await h._initialize();
  return h;
}

export class TestHost {
  readonly clock: TestClock;
  readonly stateDir: string;
  readonly #ext: Extension;
  readonly #conn: Conn;
  readonly #toExt: PassThrough;
  readonly #o: TestHostOptions;
  readonly #scopes = new Set<string>();
  readonly #kv = new Map<string, Map<string, Uint8Array>>();
  readonly #opened: Opened[] = [];
  readonly #events: { scopeId: string; accepted: AcceptedEvent }[] = [];
  readonly #causal = new Map<
    string,
    { scopeId: string; root: string; depth: number }
  >();
  readonly #works: Work[];
  readonly #sources = new Map<string, SourceDecl>();
  readonly #writers = new Map<
    string,
    { mediaType: string; chunks: Uint8Array[] }
  >();
  readonly #artifacts: TestArtifact[] = [];
  // The files the caller holds (file), and how many calls in progress name
  // each, which artifact.read serves.
  readonly #files = new Map<string, TestArtifact & { name: string }>();
  readonly #reading = new Map<string, number>();
  readonly #progress = new Map<string, string>();
  readonly #captured: TelemetryEvent[] = [];
  readonly #secretResolves: SecretResolveParams[] = [];
  readonly #config: TestConfigService;
  readonly #setups = new Map<string, TestSetupSession>();
  readonly #timers = new Map<string, TestTimer>();
  /** The Work the extension's start gate holds, by ID: the hold's reason. */
  readonly #holds = new Map<string, string>();
  readonly #settled = new Map<string, string>();
  /** The settlements by key, as the runtime dedupes them. */
  readonly #settleKeys = new Map<string, { work: string; event: string }>();
  readonly #cancelled = new Map<string, string>();
  /** The probe runs in progress through a connection or with secrets given, by grant: what secret.resolve may read under it. */
  /** The secrets the extension keeps for itself now (Host.keepSecret), by name. */
  readonly keptSecrets = new Map<string, string>();
  readonly #probeGrants = new Map<
    string,
    {
      scopeId: string;
      connection?: string;
      values: Record<string, string>;
      given: Record<string, string>;
    }
  >();
  /** The webhook paths the last configure registered. */
  #paths: string[] = [];
  #kvVersion: number;
  #calls = 0;
  /** The runs executor.* calls started, by run ID: where their persist_recovery goes. */
  readonly #runs = new Map<
    string,
    {
      persist: Persist | undefined;
      answered: (() => void) | undefined;
      err: unknown;
      confine: { sandbox: boolean; container: boolean };
    }
  >();
  readonly #sweeps = new Map<
    string,
    (ids: string[]) => Iterable<string> | Promise<Iterable<string>>
  >();
  /** The reconciles, sweeps and acquisitions in progress, by ID: what provider.owner_status quoting it answers. */
  readonly #reconciles = new Map<string, TestStatusFn>();
  /** The acquisitions in progress at a site, by call ID: where site.run quoting it runs. */
  readonly #siteCalls = new Map<string, { type: string; site: string }>();
  /** The steps of the acquisitions in progress, by call ID: where provider.step quoting it goes. */
  readonly #stepCalls = new Map<string, { type: string; steps: string[] }>();
  /** The tunnel runs the host holds open, by run ID: where tunnel.url quoting it goes. */
  readonly #tunnelRuns = new Map<
    string,
    (url: string, refused: boolean) => void
  >();

  constructor(ext: Extension, o: TestHostOptions) {
    this.#ext = ext;
    this.#o = o;
    this.clock = o.clock ?? new TestClock();
    this.stateDir = o.stateDir ?? "/sdktest/state";
    this.#kvVersion = o.kvVersion ?? 0;
    this.#config = new TestConfigService(o.config);
    this.#works = [...(o.works ?? [])];
    for (const s of o.scopes ?? []) this.#scopes.add(s);
    for (const w of this.#works) this.#scopes.add(w.scope_id);
    for (const s of Object.keys(o.secrets ?? {})) this.#scopes.add(s);
    for (const k of o.kv ?? []) this.#put(k.namespace, k.key, toBytes(k.value));
    for (const e of o.events ?? []) {
      this.#scopes.add(e.scopeId);
      this.#accept(e.scopeId, e.event, "");
    }
    this.#toExt = new PassThrough();
    const fromExt = new PassThrough();
    ext.serve(this.#toExt, fromExt);
    this.#conn = new Conn(fromExt, this.#toExt, (method, raw, signal) =>
      this.#handle(method, raw, signal),
    );
  }

  /** @internal */
  async _initialize(): Promise<void> {
    await this.#conn.call("initialize", {
      protocol_versions: [1],
      host: { name: "sdktest", version: "0" },
      state_dir: this.stateDir,
      ...(this.#o.configDir ? { config_dir: this.#o.configDir } : {}),
      ...this.#containerInit(),
      ...this.#executorInit(),
      ...this.#resourceInit(),
    });
  }

  #executorInit(): Record<string, unknown> {
    const names = (this.#ext.manifest.provides.executors ?? []).map(
      (x) => x.name,
    );
    if (names.length === 0) return {};
    return {
      executor_dirs: Object.fromEntries(
        names.map((n) => [
          n,
          this.#o.executorDirs?.[n] ?? `${this.stateDir}/executors/${n}`,
        ]),
      ),
    };
  }

  #resourceInit(): Record<string, unknown> {
    const types = (this.#ext.manifest.provides.resources ?? []).map(
      (r) => r.type,
    );
    if (types.length === 0) return {};
    return {
      resource_dirs: Object.fromEntries(
        types.map((typ) => [
          typ,
          this.#o.resourceDirs?.[typ] ?? `${this.stateDir}/resources/${typ}`,
        ]),
      ),
    };
  }

  #containerInit(): Record<string, unknown> {
    const o = this.#o;
    if (!this.#ext.manifest.provides.containers?.length) return {};
    return {
      ...(o.containerDirs ? { container_dirs: o.containerDirs } : {}),
      container_host: this.containerHost,
      ...(o.containerFormerHosts?.length
        ? { container_former_hosts: o.containerFormerHosts }
        : {}),
    };
  }

  /** The host's container label the extension was given. */
  get containerHost(): string {
    return this.#o.containerHost ?? "sdktest-host";
  }

  /** Ends the served connection. */
  close(): void {
    this.#toExt.end();
  }

  /** The host clock's time. */
  now(): string {
    return this.clock.now();
  }

  // Calls into the extension.

  /** Makes any host-to-extension call, for a surface without a helper. */
  call(method: string, p: unknown): Promise<unknown> {
    return this.#conn.call(method, p);
  }

  /**
   * Applies a configuration generation. Each entry's scope becomes
   * configured, and the sources the result registers can be delivered to,
   * reconciled and sent webhooks.
   */
  async configure(
    entries: ConfigEntry[],
    o: {
      disabled?: ConfigEntry[];
      publicUrl?: string;
      /** The bindings whose container provider the extension declares. */
      containers?: ContainerUse[];
    } = {},
  ): Promise<ConfigureResult> {
    const out = result(
      ConfigureResult,
      "configure",
      await this.#conn.call("configure", {
        generation: `sdktest-${++this.#calls}`,
        entries,
        ...(o.disabled ? { disabled: o.disabled } : {}),
        ...(o.publicUrl ? { public_url: o.publicUrl } : {}),
        ...(o.containers?.length ? { containers: o.containers } : {}),
        kv: {
          stored: this.#kvVersion,
          declared: this.#ext.manifest.kv_version ?? 0,
        },
      }),
    );
    for (const e of entries) this.#scopes.add(e.scope_id);
    this.#sources.clear();
    for (const s of out.sources ?? []) this.#sources.set(s.name, s);
    this.#paths = out.webhook_paths ?? [];
    this.#kvVersion = out.kv_version;
    return out;
  }

  /**
   * Checks a config object as config check does: throws the extension's
   * refusal, one only by rules added later (ConfigDiagnostic.later) included,
   * which carries each diagnostic with later set.
   */
  async validate(kind: string, type: string, config: unknown): Promise<void> {
    const out = (await this.#conn.call("validate", { kind, type, config })) as
      ValidateResult | undefined;
    if (out?.later_refusals?.length)
      throw new ConfigError(
        out.later_refusals.map((d) => ({ ...d, later: true })),
      );
  }

  /**
   * Calls a declared operation with input as its data, by the kind the
   * manifest declares. Unset authority fields default: the first
   * configured scope, Work "sdktest-work", execution "sdktest-execution",
   * an expiry an hour from now, every declared operation and family. An
   * emission is accepted in the authority's scope, and its commit's
   * records are written to KV, as the toolbelt would.
   */
  async operation(
    name: string,
    input: unknown = {},
    authority: Partial<Authority> = {},
  ): Promise<OperationOut> {
    const decl = this.#ext.manifest.provides.operations?.find(
      (d) => d.name === name,
    );
    if (decl === undefined)
      throw new ProtocolError(
        Code.Undeclared,
        `operation ${name} is not declared`,
      );
    const a = this.#authority(authority);
    const p = {
      operation: name,
      authority: a,
      input: { data: input },
      request_id: `sdktest-${++this.#calls}`,
    };
    if (decl.kind === "wait") {
      const plan = result(
        WaitPlan,
        "operation.wait",
        await this.#conn.call("operation.wait", p),
      );
      if (plan.answered) return { output: plan.output.data };
      return { output: plan.output.data, wait: plan };
    }
    if (decl.kind === "emit")
      return this.#emit(
        a,
        result(
          EmitPlan,
          "operation.emit",
          await this.#conn.call("operation.emit", p),
        ),
      );
    const release = this.#callFiles(p.input);
    try {
      const out = result(
        OperationResult,
        "operation.call",
        await this.#conn.call("operation.call", p),
      );
      return { output: this.#handedFile(out.output) };
    } finally {
      release();
    }
  }

  // Checks the file an input names is one the caller holds, gives the
  // extension the host's ref for it, and lets it read the file until the
  // returned function runs.
  #callFiles(input: { data: unknown }): () => void {
    const data = input.data;
    if (!isRecord(data) || data.file === undefined || data.file === null)
      return () => {};
    const named = data.file;
    if (!isRecord(named) || typeof named.id !== "string")
      throw new ProtocolError(
        Code.Invalid,
        "file is not a file the host holds",
      );
    const held = this.#files.get(named.id);
    if (held === undefined)
      throw new ProtocolError(
        Code.Unauthorized,
        "the input names a file the caller doesn't hold",
      );
    const name =
      typeof named.name === "string" && named.name !== ""
        ? named.name
        : held.name;
    input.data = { ...data, file: { ...held.ref, name } };
    const id = named.id;
    this.#reading.set(id, (this.#reading.get(id) ?? 0) + 1);
    return () => {
      const n = (this.#reading.get(id) ?? 1) - 1;
      if (n <= 0) this.#reading.delete(id);
      else this.#reading.set(id, n);
    };
  }

  // Makes a file an operation hands back one the caller holds, when it is
  // content the extension committed.
  #handedFile(output: { schema?: string; data?: unknown }): unknown {
    const data = output.data;
    if (
      output.schema !== FileSchema ||
      !isRecord(data) ||
      data.file === undefined
    )
      return data;
    const f = data.file;
    const committed = isRecord(f)
      ? this.#artifacts.find((a) => a.ref.id === f.id)
      : undefined;
    if (committed === undefined)
      throw new ProtocolError(
        Code.Invalid,
        "an operation hands back only a file the extension wrote (artifact.commit)",
      );
    const name = isRecord(f) && typeof f.name === "string" ? f.name : "";
    this.#files.set(committed.ref.id, { ...committed, name });
    return { ...data, file: { ...committed.ref, name } };
  }

  /** Asks a route handler to match one input; route.config is given as its data. */
  async route(
    handler: string,
    input: Omit<RouteInput, "event"> & {
      event: Event | AcceptedEvent;
    },
  ): Promise<RouteDecision> {
    const event =
      "event" in input.event
        ? input.event
        : { event: input.event, sequence: 1, routed: false };
    return result(
      RouteDecision,
      "route.match",
      await this.#conn.call("route.match", {
        handler,
        input: { ...input, event },
      }),
    );
  }

  /** The sample Events a route handler offers for a route of a scope, as of the clock's now. */
  async samples(
    handler: string,
    scope: Scope,
    route: Route,
  ): Promise<RouteSample[]> {
    const out = result(
      t.object({ samples: t.array(RouteSample) }, { open: true }),
      "route.samples",
      await this.#conn.call("route.samples", {
        handler,
        scope,
        route,
        now: this.now(),
      }),
    );
    return out.samples;
  }

  /** Reads one page of a registered source. */
  async reconcile(
    source: string,
    scan: Omit<Scan, "source"> = {},
  ): Promise<Snapshot> {
    const decl = this.#source(source);
    return result(
      Snapshot,
      "ingress.reconcile",
      await this.#conn.call("ingress.reconcile", {
        name: source,
        scan: { ...scan, source: decl.source },
      }),
    );
  }

  /** Reads every page of a registered source, from its first. */
  async reconcileAll(source: string): Promise<Snapshot[]> {
    const pages: Snapshot[] = [];
    let scan: Omit<Scan, "source"> = {};
    for (;;) {
      const page = await this.reconcile(source, scan);
      pages.push(page);
      if (!page.next_cursor) return pages;
      if (pages.length > 10_000)
        throw new Error(`sdktest: ${source} never stops paging`);
      scan = { scan_id: page.scan_id, cursor: page.next_cursor };
    }
  }

  /** Pushes a delivery to a registered source and accepts what it observed, as the host's ingress does. */
  async push(
    source: string,
    delivery: {
      id: string;
      body: Value;
      contentType?: string;
      receivedAt?: string;
    },
  ): Promise<{ accepted: AcceptedEvent[]; added: boolean[] }> {
    return this.#deliver({
      name: source,
      delivery: {
        id: delivery.id,
        received_at: delivery.receivedAt ?? this.now(),
        ...(delivery.contentType ? { content_type: delivery.contentType } : {}),
        body: base64(toBytes(delivery.body)),
      },
    });
  }

  /**
   * Sends one HTTP request on a webhook path, as the host's listener
   * does. A path no registered source took answers 404 here, as the
   * listener answers it, without reaching the extension.
   */
  async webhook(path: string, req: WebhookCall = {}): Promise<WebhookOut> {
    if (!this.#paths.some((p) => path === p || path.startsWith(`${p}/`)))
      return { status: 404, headers: {}, body: new Uint8Array() };
    const header: Record<string, string[]> = {};
    for (const [k, v] of Object.entries(req.headers ?? {}))
      header[k] = Array.isArray(v) ? v : [v];
    const out = result(
      WebhookHandleResult,
      "webhook.handle",
      await this.#conn.call("webhook.handle", {
        path,
        method: req.method ?? "POST",
        ...(req.query ? { query: req.query } : {}),
        ...(Object.keys(header).length ? { header } : {}),
        ...(req.body === undefined ? {} : { body: base64(toBytes(req.body)) }),
        received_at: req.receivedAt ?? this.now(),
        ...(req.forwardId ? { forward_id: req.forwardId } : {}),
      }),
    );
    return {
      status: out.status,
      headers: out.header ?? {},
      body: bytes(out.body),
    };
  }

  /**
   * Where outside services send what the configured sources take
   * (address.list). It throws for one the host would drop: a source the
   * last configure didn't register, or a path it doesn't serve.
   */
  async addresses(): Promise<DeliveryAddress[]> {
    const out = result(
      AddressListResult,
      "address.list",
      await this.#conn.call("address.list", {}),
    );
    const seen = new Set<string>();
    for (const a of out.addresses ?? []) {
      const key = `${a.source}\0${a.name ?? ""}`;
      if (!this.#sources.has(a.source))
        throw invalid(`address of ${a.source}: no such source`);
      if (seen.has(key))
        throw invalid(
          `address of ${a.source}: ${a.name ?? ""} is listed twice`,
        );
      seen.add(key);
      if (a.secret && a.path !== undefined)
        throw invalid(
          `address of ${a.source}: a secret one is listed without its path`,
        );
      if (!a.secret) this.#checkServed(a.source, a.path ?? "");
    }
    return out.addresses ?? [];
  }

  /** The path of an address listed as secret, as an admin is shown it (address.reveal). */
  async revealAddress(source: string, name = ""): Promise<string> {
    const out = result(
      AddressRevealResult,
      "address.reveal",
      await this.#conn.call("address.reveal", {
        source,
        ...(name ? { name } : {}),
      }),
    );
    this.#checkServed(source, out.path);
    return out.path;
  }

  /**
   * What a config field of a configured entry can name (choice.list). It
   * throws for a field the manifest doesn't declare for the entry's type, as
   * the host never asks for one, and for a list the host would refuse: over
   * 1000 choices, or one with no value.
   */
  async choices(
    entry: { scopeId: string; type: string; name: string },
    field: string,
  ): Promise<ChoiceListResult> {
    const { extensions } = this.#ext.manifest.provides;
    if (
      !extensions?.some(
        (d) => d.type === entry.type && d.choices?.includes(field),
      )
    )
      throw invalid(`${entry.type} declares no choices for ${field}`);
    const out = result(
      ChoiceListResult,
      "choice.list",
      await this.#conn.call("choice.list", {
        scope_id: entry.scopeId,
        type: entry.type,
        entry: entry.name,
        field,
      }),
    );
    const choices = out.choices ?? [];
    if (choices.length > 1000) throw invalid("over 1000 choices");
    if (choices.some((c) => c.value.trim() === ""))
      throw invalid("a choice has no value");
    return out;
  }

  #checkServed(source: string, path: string): void {
    const at = path.split("?")[0]!;
    if (!this.#paths.some((p) => at === p || at.startsWith(`${p}/`)))
      throw invalid(
        `address of ${source}: its path is not one the extension serves`,
      );
  }

  /** Asks a Work kind's trigger which of inputs triggers the next execution. */
  async trigger(kind: string, inputs: Event[]): Promise<number> {
    const out = result(
      t.object({ index: t.integer() }, { open: true }),
      "work_kind.trigger",
      await this.#conn.call("work_kind.trigger", { kind, inputs }),
    );
    return out.index;
  }

  /** Runs a background task once. */
  async task(name: string): Promise<void> {
    await this.#conn.call("task.run", { task: name });
  }

  /** Runs a doctor check, with an empty configuration view unless config is given. */
  async check(
    name: string,
    o: { deep?: boolean; config?: unknown } = {},
  ): Promise<CheckRunResult> {
    return (await this.#conn.call("check.run", {
      check: name,
      ...(o.deep ? { deep: true } : {}),
      config: o.config ?? {},
    })) as CheckRunResult;
  }

  /**
   * Asks the extension's secret scheme for the value reference names
   * (secret.serve), as the host's resolver does: the value, or the code it
   * refused with. An answer with both, or neither, fails the call.
   */
  async serveSecret(
    scheme: string,
    reference: string,
  ): Promise<SecretServeResult> {
    const out = result(
      SecretServeResult,
      "secret.serve",
      await this.#conn.call("secret.serve", { scheme, reference }),
    );
    if (!out.value === !out.code)
      throw invalid(
        "secret.serve answered both a value and a code, or neither",
      );
    return out;
  }

  /**
   * Asks a writable secret scheme to store value under name for owner
   * (secret.store): the reference that reads it back, or the code it
   * refused with. Unless given, owner is "sdktest-store" and there is no
   * config.
   */
  async storeSecret(
    scheme: string,
    name: string,
    value: string,
    o: { owner?: string; config?: unknown } = {},
  ): Promise<SecretStoreResult> {
    const out = result(
      SecretStoreResult,
      "secret.store",
      await this.#conn.call("secret.store", {
        scheme,
        name,
        value,
        ...(o.config === undefined ? {} : { config: o.config }),
        owner: o.owner ?? "sdktest-store",
      }),
    );
    if (!out.reference === !out.code)
      throw invalid(
        "secret.store answered both a reference and a code, or neither",
      );
    return out;
  }

  /** Asks a writable secret scheme to remove what reference names (secret.delete): empty, or the code it refused with. */
  async deleteSecret(
    scheme: string,
    reference: string,
    o: { owner?: string } = {},
  ): Promise<SecretDeleteResult> {
    return result(
      SecretDeleteResult,
      "secret.delete",
      await this.#conn.call("secret.delete", {
        scheme,
        reference,
        owner: o.owner ?? "sdktest-store",
      }),
    );
  }

  /**
   * The extension's secret scheme as the host reaches it over the wire
   * (sdktest.Host.SecretProvider): each call is one secret.serve,
   * secret.store or secret.delete, a refused one throwing SecretRefusal
   * with its code.
   */
  secretProvider(scheme: string): TestSecretProvider {
    const refuse = (code: string | undefined): void => {
      if (code) throw new SecretRefusal(code);
    };
    return {
      serve: async (reference) => {
        const out = await this.serveSecret(scheme, reference);
        refuse(out.code);
        return out.value!;
      },
      store: async (name, value, o = {}) => {
        const out = await this.storeSecret(scheme, name, value, o);
        refuse(out.code);
        return out.reference!;
      },
      delete: async (reference, o = {}) => {
        refuse((await this.deleteSecret(scheme, reference, o)).code);
      },
    };
  }

  /**
   * Asks the extension's credential verifier of type about token
   * (credential.verify) under a trusted issuer's config, as the host does
   * (sdktest.Host.Verify): the answer, or the ProtocolError it refused
   * with. Unless given, the issuer's ID is "sdktest-issuer" and its config
   * empty. The answer must name a subject and a valid expires_at.
   */
  async verify(
    type: string,
    token: string,
    o: { issuer?: string; config?: unknown } = {},
  ): Promise<CredentialVerifyResult> {
    const out = result(
      CredentialVerifyResult,
      "credential.verify",
      await this.#conn.call("credential.verify", {
        type,
        issuer: o.issuer ?? "sdktest-issuer",
        config: {
          schema: "core.auth.issuer.v1",
          data: o.config ?? {},
        },
        token,
      }),
    );
    if (Number.isNaN(Date.parse(out.expires_at)))
      throw invalid("credential.verify answered without a valid expires_at");
    return out;
  }

  /**
   * The extension's credential verifier of type, under one trusted
   * issuer's config, as the host reaches it over the wire: each verify is
   * one credential.verify, a refusal or failure thrown as
   * CredentialRefusal.
   */
  /**
   * The extension's actions, requests and panels as the host reaches them
   * over the wire (extproc's remoteActions): each call one work.actions,
   * work.act, work.requests or view.render, its answer checked as the host
   * reads it. An invocation's refusal throws the OperationError (or
   * ProtocolError) it crossed as. An extension that serves no requests or
   * no panels shows none, as the host treats it.
   */
  actionProvider(): TestActionProvider {
    const provides = this.#ext.manifest.provides;
    return {
      actions: async (target) => {
        if (!provides.actions) return [];
        const out = result(
          WorkActionsResult,
          "work.actions",
          await this.#conn.call("work.actions", { target }),
        );
        const actions = out.actions ?? [];
        if (!provides.secret_actions && actions.some((a) => a.secret))
          throw new ProtocolError(
            "undeclared_secret_action",
            "an action asks for a secret without secret_actions",
          );
        return actions;
      },
      invoke: async (c) => {
        if (!provides.actions)
          throw invalid("the extension declares no actions");
        const out = result(
          WorkActResult,
          "work.act",
          await this.#conn.call("work.act", {
            target: c.target,
            action: c.action,
            ...(c.input ? { input: c.input } : {}),
            ...(c.opening ? { opening: c.opening } : {}),
            caller: c.caller,
          }),
        );
        const e = out.event;
        if (
          e.id ||
          e.source ||
          e.delivery_id ||
          e.causation_id ||
          e.execution_id ||
          e.work_id
        )
          throw invalid("work.act planned an Event with host-assigned fields");
        if (!(provides.families ?? []).some((f) => f.type === e.type))
          throw new ProtocolError(Code.Undeclared, "family not declared");
        return {
          event: {
            type: e.type,
            ...(e.correlation_key
              ? { correlation_key: e.correlation_key }
              : {}),
            ...(e.data === undefined ? {} : { data: e.data }),
          },
          ...(out.message ? { message: out.message } : {}),
        };
      },
      requests: async (target) => {
        if (!provides.actions) return [];
        let raw: unknown;
        try {
          raw = await this.#conn.call("work.requests", { target });
        } catch (err) {
          if (err instanceof ProtocolError && err.code === Code.MethodNotFound)
            return [];
          throw err;
        }
        const out = result(WorkRequestsResult, "work.requests", raw);
        return (out.requests ?? []).map((r): RequestInfo => {
          const { settled_at, ...rest } = r;
          return {
            ...rest,
            state: r.state as RequestInfo["state"],
            ...(settled_at ? { settledAt: new Date(settled_at) } : {}),
          };
        });
      },
      panels: async (target) => {
        if (!provides.panels) return [];
        const out = result(
          ViewRenderResult,
          "view.render",
          await this.#conn.call("view.render", { target }),
        );
        return (out.panels ?? []).map((p): Panel => ({
          ...p,
          sections: p.sections.map(({ messages, ...s }) => ({
            ...s,
            ...(messages
              ? {
                  messages: messages.map((m) => {
                    const { at, ...line } = m;
                    return {
                      ...line,
                      from: m.from as "operator" | "participant" | "note",
                      ...(at ? { at: new Date(at) } : {}),
                    };
                  }),
                }
              : {}),
          })),
        }));
      },
    };
  }

  /** Asks for the extension's annotations of work (work.annotate), as the host does. */
  async annotate(work: Work): Promise<Annotation[]> {
    const out = result(
      WorkAnnotateResult,
      "work.annotate",
      await this.#conn.call("work.annotate", { work }),
    );
    return out.annotations ?? [];
  }

  /**
   * Runs one of the extension's probes (probe.serve) as the host's
   * probe.run does: arguments it doesn't declare, or a required one
   * missing, are refused before the probe sees them. With connection, the
   * run goes through that connection in scopeId, and the probe may read
   * its values (default none) until the run ends. secrets are those an
   * operator gives the run, by name, which only a probe that takes them may
   * be given.
   */
  async probe(
    name: string,
    args: Record<string, string> = {},
    o: {
      scopeId?: string;
      connection?: ConnectionEntry;
      values?: Record<string, string>;
      secrets?: Record<string, string>;
    } = {},
  ): Promise<ProbeRunResult> {
    const decl = this.#ext.manifest.provides.probes?.find(
      (p) => p.name === name,
    );
    if (decl === undefined)
      throw new ProtocolError(Code.NotFound, "no such probe");
    for (const a of decl.args ?? [])
      if (a.required && !args[a.name])
        throw invalid(`argument ${a.name} is required`);
    for (const k of Object.keys(args))
      if (!(decl.args ?? []).some((a) => a.name === k))
        throw invalid(`the probe takes no argument ${k}`);
    const given = o.secrets ?? {};
    const secrets = Object.keys(given).sort();
    if (secrets.length && !decl.secrets)
      throw invalid("the probe takes no secrets");
    const granted = o.connection !== undefined || secrets.length > 0;
    const grant = granted ? randomBytes(8).toString("hex") : "";
    if (granted)
      this.#probeGrants.set(grant, {
        scopeId: o.scopeId ?? "",
        ...(o.connection ? { connection: o.connection.id } : {}),
        values: o.values ?? {},
        given,
      });
    try {
      return result(
        ProbeRunResult,
        "probe.serve",
        await this.#conn.call("probe.serve", {
          name,
          ...(Object.keys(args).length ? { args } : {}),
          ...(o.scopeId ? { scope_id: o.scopeId } : {}),
          ...(o.connection ? { connection: o.connection } : {}),
          ...(granted ? { grant } : {}),
          ...(secrets.length ? { secrets } : {}),
        }),
      );
    } finally {
      this.#probeGrants.delete(grant);
    }
  }

  /** Starts a sign-in as the host does for a client of its API (signin.start). */
  async startSignIn(
    kind: string,
    name: string,
    o: {
      args?: Record<string, string>;
      secrets?: Record<string, string>;
      redirect?: string;
      caller?: { kind: string; id: string };
    } = {},
  ): Promise<SignInStartResult> {
    return result(
      SignInStartResult,
      "signin.start",
      await this.#conn.call("signin.start", {
        kind,
        name,
        ...(o.args ? { args: o.args } : {}),
        ...(o.secrets ? { secrets: o.secrets } : {}),
        redirect: o.redirect ?? "https://app.example/back",
        caller: o.caller ?? { kind: "operator", id: "local" },
      }),
    );
  }

  /** Hands a sign-in what the browser came back with (signin.complete). */
  async completeSignIn(name: string, query: string): Promise<SignIn> {
    return result(
      SignIn,
      "signin.complete",
      await this.#conn.call("signin.complete", { name, query }),
    );
  }

  /** The sign-ins the extension keeps (signin.list). */
  async signIns(): Promise<SignIn[]> {
    const out = result(
      SignInListResult,
      "signin.list",
      await this.#conn.call("signin.list", {}),
    );
    return out.sign_ins ?? [];
  }

  /** Has the extension revoke and drop a sign-in (signin.forget). */
  async forgetSignIn(name: string): Promise<void> {
    await this.#conn.call("signin.forget", { name });
  }

  credentialVerifier(
    type: string,
    o: { issuer?: string; config?: unknown } = {},
  ): TestCredentialVerifier {
    return {
      verify: async (token) => {
        let out: CredentialVerifyResult;
        try {
          out = await this.verify(type, token, o);
        } catch (err) {
          if (
            err instanceof ProtocolError &&
            (err.code === Code.Unauthorized || err.code === Code.Internal)
          )
            throw new CredentialRefusal(err.code);
          throw err;
        }
        return {
          subject: out.subject,
          ...(out.name ? { name: out.name } : {}),
          groups: out.groups ?? [],
          expiresAt: new Date(out.expires_at),
        };
      },
    };
  }

  /**
   * The extension's container provider of type as the host reaches it over
   * the wire (extproc's remoteContainer): each call one
   * container_provider.* request, its answer checked as the host reads it.
   */
  containerProvider(type: string): TestContainerProvider {
    const call = async <S extends Type<unknown>>(
      schema: S,
      method: string,
      p: Record<string, unknown>,
    ): Promise<Infer<S>> =>
      result(
        schema,
        `container_provider.${method}`,
        await this.#conn.call(`container_provider.${method}`, { type, ...p }),
      );
    const done = t.object({}, { open: true });
    return {
      plan: (owner, policy, needs, launch) =>
        call(ContainerPlan, "plan", {
          owner,
          config: containerPayload(policy.config),
          paths: policy.paths ?? {},
          needs,
          launch,
          ...(policy.placement ? { placement: policy.placement } : {}),
        }),
      create: (plan, labels) =>
        call(ContainerCreated, "create", { plan, labels }),
      signal: async (ref, signal) => {
        await call(done, "signal", { ref, signal });
      },
      stop: async (ref, graceMs) => {
        await call(done, "stop", {
          ref,
          ...(graceMs > 0 ? { grace_millis: Math.floor(graceMs) } : {}),
        });
      },
      inspect: (ref) => call(ContainerState, "inspect", { ref }),
      list: async (owner) =>
        (await call(ContainerList, "list", { owner })).containers.filter((s) =>
          hostLabelled(owner, s),
        ),
      remove: async (ref) => {
        await call(done, "remove", { ref });
      },
      forward: async (config) =>
        (
          await call(ContainerForward, "forward", {
            config: containerPayload(config),
          })
        ).address ?? "",
      place: (owner, config, prefer) =>
        call(Placement, "place", {
          owner,
          config: containerPayload(config),
          ...(prefer ? { prefer } : {}),
        }),
      siteRun: async (placement, c) =>
        siteRan(
          await call(SiteResult, "site_run", {
            placement,
            command: siteCommand(c),
          }),
        ),
      storeRun: async (placement, c) => {
        const out = await call(StoreResult, "store_run", {
          placement,
          command: {
            key: c.key,
            from: siteCommand(c.from),
            ...(c.to ? { to: siteCommand(c.to) } : {}),
          },
        });
        return {
          from: siteRan(out.from),
          ...(out.to ? { to: siteRan(out.to) } : {}),
        };
      },
      collect: async (ref) => {
        await call(done, "collect", { ref });
      },
      deliverForward: async (ref, material) => {
        await call(done, "deliver_forward", { ref, material });
      },
      reattach: (ref, at) =>
        call(ContainerCreated, "reattach", {
          ref,
          pin: at.pin,
          paths: at.paths,
          ...(at.tokenFile ? { token_file: at.tokenFile } : {}),
          ...(at.sameHost ? { same_host: true } : {}),
        }),
    };
  }

  /**
   * The extension's resource provider of type as the host reaches it over
   * the wire (extproc's remoteProvider): each call one provider.* or
   * validate request. reconcile and sweep answer the provider's
   * provider.owner_status from status while they run, and an acquisition,
   * refresh or read given a site runs its site.run there, as the host does.
   */
  resourceProvider(type: string): TestResourceProvider {
    const decl = this.#ext.manifest.provides.resources?.find(
      (r) => r.type === type,
    );
    const call = async <S extends Type<unknown>>(
      schema: S,
      method: string,
      p: Record<string, unknown>,
    ): Promise<Infer<S>> =>
      result(schema, method, await this.#conn.call(method, { type, ...p }));
    const passes = async <T>(
      status: TestStatusFn,
      fn: (id: string) => Promise<T>,
    ): Promise<T> => {
      const id = randomBytes(8).toString("hex");
      this.#reconciles.set(id, status);
      try {
        return await fn(id);
      } finally {
        this.#reconciles.delete(id);
      }
    };
    const validate = (kind: string, config: unknown, mode?: string) =>
      call(ValidateResult, "validate", {
        kind,
        config: config ?? {},
        ...(mode ? { mode } : {}),
      });
    // The call site.run quotes at a site, for a type declared with sites.
    const placed = (id: string | undefined): string | undefined => {
      if (id === undefined || !decl?.sites) return undefined;
      const siteCall = randomBytes(8).toString("hex");
      this.#siteCalls.set(siteCall, { type, site: id });
      return siteCall;
    };
    const instance = (r: TestInstance) => ({
      id: r.id,
      kind: r.kind,
      ...(r.ref ? { ref: r.ref } : {}),
      owner: r.owner,
      config: { schema: "core.config.resource.v1", data: r.config ?? {} },
      ...(r.hostEnv && Object.keys(r.hostEnv).length > 0
        ? { host_env: r.hostEnv }
        : {}),
    });
    return {
      acquire: async (owner, config, r = {}) => {
        const siteCall = placed(r.site);
        const stepCall = randomBytes(8).toString("hex");
        const steps: string[] = [];
        this.#stepCalls.set(stepCall, { type, steps });
        if (r.status) this.#reconciles.set(stepCall, r.status);
        try {
          const out = await call(ResourceResult, "provider.acquire", {
            owner,
            config: { schema: "core.config.resource.v1", data: config ?? {} },
            ...(r.mode ? { mode: r.mode } : {}),
            params: r.params ?? {},
            ...(r.hostEnv && Object.keys(r.hostEnv).length > 0
              ? { host_env: r.hostEnv }
              : {}),
            ...(r.files?.length ? { files: r.files } : {}),
            ...(r.version ? { version: r.version } : {}),
            ...(r.readOnly ? { read_only: true } : {}),
            call: stepCall,
            ...(siteCall
              ? {
                  site: {
                    id: r.site,
                    call: siteCall,
                    ...(this.#o.stores?.[r.site!]
                      ? { store: `store of ${r.site}` }
                      : {}),
                  },
                }
              : {}),
          });
          return {
            resource: out.resource,
            log: out.log ?? "",
            steps,
            setupFailed: out.setup_failed === true,
          };
        } finally {
          if (siteCall) this.#siteCalls.delete(siteCall);
          this.#stepCalls.delete(stepCall);
          this.#reconciles.delete(stepCall);
        }
      },
      lookup: async (owner, ref) =>
        (await call(ResourceResult, "provider.lookup", { owner, ref }))
          .resource,
      refresh: async (owner, config, r = {}) => {
        const siteCall = placed(r.site);
        try {
          return await call(ResourceVersion, "provider.refresh", {
            owner,
            config: { schema: "core.config.resource.v1", data: config ?? {} },
            ...(r.hostEnv && Object.keys(r.hostEnv).length > 0
              ? { host_env: r.hostEnv }
              : {}),
            ...(r.ref ? { ref: r.ref } : {}),
            ...(r.look ? { look: true } : {}),
            ...(siteCall ? { site: { id: r.site, call: siteCall } } : {}),
          });
        } finally {
          if (siteCall) this.#siteCalls.delete(siteCall);
        }
      },
      read: async (owner, config, r) => {
        const siteCall = placed(r.site);
        try {
          const got = await call(ProviderReadResult, "provider.read", {
            owner,
            config: { schema: "core.config.resource.v1", data: config ?? {} },
            ...(r.hostEnv && Object.keys(r.hostEnv).length > 0
              ? { host_env: r.hostEnv }
              : {}),
            version: r.version,
            files: r.files,
            ...(siteCall ? { site: { id: r.site, call: siteCall } } : {}),
          });
          return got.files ?? {};
        } finally {
          if (siteCall) this.#siteCalls.delete(siteCall);
        }
      },
      make: (r) => call(ProviderMakeResult, "provider.make", instance(r)),
      reach: (r, access) =>
        call(ProviderReachResult, "provider.reach", { ...instance(r), access }),
      remove: async (r) => {
        await this.#conn.call("provider.remove", { type, ...instance(r) });
      },
      reconcile: (status) =>
        passes(status, (id) =>
          call(ResourceReport, "provider.reconcile", { reconcile: id }),
        ),
      sweep: (status) =>
        passes(status, (id) =>
          call(ResourceSweepReport, "provider.sweep", { reconcile: id }),
        ),
      unsaved: async () =>
        (await call(ProviderUnsavedResult, "provider.unsaved", {})).resources ??
        [],
      modeDefault: async (config) =>
        (await validate("resource_mode", config)).mode ?? "",
      sandboxWorkspace: async (config, mode) => {
        await validate("resource_sandbox", config, mode);
      },
      needsSite: async (config) =>
        (await validate("resource_site", config)).site === true,
    };
  }

  /**
   * The extension's sandbox provider of type as the host reaches it over
   * the wire (extproc's remoteSandbox): plan answers the plan with the
   * digest the host pins (sandboxDigest), and adopt is one call.
   */
  sandboxProvider(type: string): TestSandboxProvider {
    return {
      plan: async (owner, policy, needs, launch) => {
        const plan = result(
          SandboxPlan,
          "sandbox_provider.plan",
          await this.#conn.call("sandbox_provider.plan", {
            type,
            owner,
            config: {
              schema: "core.config.sandbox.v1",
              data: policy.config ?? {},
            },
            paths: policy.paths ?? {},
            needs,
            launch,
          }),
        );
        return { ...plan, digest: sandboxDigest(plan.argv ?? [], plan.data) };
      },
      adopt: async (plan, parent, root) => {
        await this.#conn.call("sandbox_provider.adopt", {
          type,
          plan,
          parent,
          root,
        });
      },
    };
  }

  /**
   * The extension's tunnel provider of type as the host runs it (extproc's
   * remoteTunnel): start holds one tunnel.run open, taking the URLs the
   * run publishes as the host does (refusing one checkPublicURL refuses),
   * until stop cancels it.
   */
  tunnelProvider(type: string): TestTunnelProvider {
    return {
      start: (addr, config) => {
        const run = randomBytes(8).toString("hex");
        const urls: string[] = [];
        const refused: string[] = [];
        // next hands out each URL the run publishes once, in order,
        // refused ones included.
        const published: { url: string; refused: boolean }[] = [];
        let read = 0;
        const waiting: (() => void)[] = [];
        this.#tunnelRuns.set(run, (url, refuse) => {
          (refuse ? refused : urls).push(url);
          published.push({ url, refused: refuse });
          for (const w of waiting.splice(0)) w();
        });
        const abort = new AbortController();
        const ended = this.#conn
          .call(
            "tunnel.run",
            {
              type,
              run,
              addr,
              config: { schema: "core.config.tunnel.v2", data: config ?? {} },
            },
            abort.signal,
          )
          .then(
            (): { stopped: boolean; error?: unknown } => ({
              stopped: abort.signal.aborted,
            }),
            (err: unknown) => ({
              stopped: abort.signal.aborted,
              ...(abort.signal.aborted ? {} : { error: err }),
            }),
          )
          .finally(() => this.#tunnelRuns.delete(run));
        const take = (): string => {
          const got = published[read++]!;
          if (got.refused)
            throw new Error(
              `the host refused the URL ${JSON.stringify(got.url)}: a public URL is an http(s) URL with a host and no credentials`,
            );
          return got.url;
        };
        return {
          urls,
          refused,
          next: async () => {
            if (read < published.length) return take();
            const more = await Promise.race([
              new Promise<true>((resolve) => waiting.push(() => resolve(true))),
              ended,
            ]);
            if (more === true && read < published.length) return take();
            throw more === true
              ? new Error("the tunnel run published nothing")
              : (more.error ??
                  new Error("the tunnel run ended before publishing a URL"));
          },
          ended,
          stop: async () => {
            abort.abort();
            await ended;
          },
        };
      },
      validate: async (config) => {
        await this.#conn.call("validate", { kind: "tunnel", type, config });
      },
    };
  }

  /**
   * The extension's executor of name as the host reaches it over the wire
   * (extproc's remoteExecutor): run, recover and resume each one call,
   * their persist_recovery answered by the persist the call was given
   * (refused without one), the handle's wait one executor.wait, and each
   * control one call, refused without one when the manifest doesn't
   * declare it.
   */
  executor(name: string): TestExecutor {
    const decl = this.#ext.manifest.provides.executors?.find(
      (x) => x.name === name,
    );
    return testExecutor(name, {
      call: (method, p, signal) => this.#conn.call(method, p, signal),
      open: (run, persist, answered, confine) => {
        const r = { persist, answered, err: undefined as unknown, confine };
        this.#runs.set(run, r);
        return { persistErr: () => r.err };
      },
      close: (run) => this.#runs.delete(run),
      sweeps: this.#sweeps,
      decl,
    });
  }

  /**
   * The extension's backup destination of type under one configured
   * target, as the host reaches it over the wire (extproc's
   * remoteBackupDestination). Unless given, the target's name is
   * "sdktest-destination" and its config empty.
   */
  backupDestination(
    type: string,
    o: { name?: string; config?: unknown } = {},
  ): TestBackupDestination {
    const target = {
      type,
      name: o.name ?? "sdktest-destination",
      config: {
        schema: "core.config.backup_destination.v1",
        data: o.config ?? {},
      },
    };
    const done = t.object({}, { open: true });
    return {
      put: async (bundle, file, body) => {
        const upload = randomBytes(16).toString("hex");
        const source =
          body instanceof Uint8Array
            ? (async function* () {
                yield body;
              })()
            : body;
        const it = source[Symbol.asyncIterator]();
        const held = { rest: new Uint8Array() };
        let started = false;
        try {
          for (let offset = 0; ;) {
            const want = Math.min(file.size - offset, MaxChunkBytes);
            const chunk = await readUpTo(it, held, want);
            if (chunk.length < want)
              throw new Error(`reading ${file.path}: unexpected end`);
            const final = offset + want === file.size;
            started = true;
            result(
              done,
              "backup_destination.write",
              await this.#conn.call("backup_destination.write", {
                target,
                bundle,
                path: file.path,
                size: file.size,
                upload,
                offset,
                ...(chunk.length > 0 ? { chunk: base64(chunk) } : {}),
                ...(final ? { final: true } : {}),
              }),
            );
            offset += want;
            if (final) return;
          }
        } catch (err) {
          if (started)
            await this.#conn
              .call("backup_destination.abort", { upload })
              .catch(() => {});
          throw err;
        } finally {
          await it.return?.();
        }
      },
      list: async () =>
        result(
          BackupListResult,
          "backup_destination.list",
          await this.#conn.call("backup_destination.list", { target }),
        ).bundles ?? [],
      files: async (bundle) =>
        (
          result(
            BackupFilesResult,
            "backup_destination.files",
            await this.#conn.call("backup_destination.files", {
              target,
              bundle,
            }),
          ).files ?? []
        ).map((f) => ({ path: f.path, size: f.size })),
      read: async (bundle, path, offset, length) => {
        const out = result(
          BackupReadResult,
          "backup_destination.read",
          await this.#conn.call("backup_destination.read", {
            target,
            bundle,
            path,
            offset,
            length: Math.min(length, MaxChunkBytes),
          }),
        );
        return { chunk: bytes(out.chunk), eof: out.eof === true };
      },
      prunes:
        this.#ext.manifest.provides.backup_destinations?.some(
          (x) => x.type === type && x.prune === true,
        ) ?? false,
      stored: async () =>
        (
          result(
            BackupStoredResult,
            "backup_destination.stored",
            await this.#conn.call("backup_destination.stored", { target }),
          ).stored ?? []
        ).map((s) => ({ name: s.name, modified: new Date(s.modified) })),
      delete: async (bundle, path) => {
        result(
          done,
          "backup_destination.delete",
          await this.#conn.call("backup_destination.delete", {
            target,
            bundle,
            path,
          }),
        );
      },
    };
  }

  /** A run's brokers, as extproc's confine serves them. */
  async #confine(method: string, raw: unknown): Promise<unknown> {
    const runID = params(
      t.object({ run_id: t.string() }, { open: true }),
      raw,
    ).run_id;
    const run = this.#runs.get(runID);
    if (run === undefined)
      throw new ProtocolError(
        Code.Conflict,
        "run is not served by this process",
      );
    const sandbox = method.startsWith("sandbox.");
    const broker = sandbox ? this.#o.sandbox : this.#o.container;
    if (!(sandbox ? run.confine.sandbox : run.confine.container) || !broker)
      throw new ProtocolError(
        Code.Unsupported,
        `the binding declares no ${sandbox ? "sandbox" : "container"}`,
      );
    const plan = (p: TestLaunchPlan) => ({
      argv: p.argv,
      ...(p.env?.length ? { env: p.env } : {}),
      ...(p.signals ? { signals: p.signals } : {}),
      ...(p.summary ? { summary: p.summary } : {}),
      ...(p.data ? { data: p.data } : {}),
      ...(p.dir ? { dir: p.dir } : {}),
      ...(p.replays ? { replays: true } : {}),
    });
    switch (method) {
      case "sandbox.plan": {
        const p = params(LaunchParams, raw);
        return plan(
          await (broker as TestSandboxBroker).plan(p.needs, p.launch, runID),
        );
      }
      case "container.launch": {
        const p = params(LaunchParams, raw);
        return plan(
          await (broker as TestContainerBroker).launch(
            p.needs,
            p.launch,
            runID,
          ),
        );
      }
      case "sandbox.adopt":
        await (broker as TestSandboxBroker).adopt(
          params(SandboxAdoptParams, raw).parent,
          runID,
        );
        return {};
      case "container.reattach": {
        const b = broker as TestContainerBroker;
        if (b.reattach === undefined)
          throw new ProtocolError(Code.NotAdoptable, "no reattach");
        return plan(
          await b.reattach(params(ContainerReattachParams, raw).run, runID),
        );
      }
      default: {
        const e = await (broker as TestContainerBroker).adopt(
          params(ContainerAdoptParams, raw).alive,
          runID,
        );
        return {
          ...(e.exited ? { exited: true } : {}),
          ...(e.exitCode ? { exit_code: e.exitCode } : {}),
          ...(e.interrupted ? { interrupted: true } : {}),
        };
      }
    }
  }

  /**
   * Sends the extension's exporter a batch of lifecycle records
   * (telemetry.export), as the host's telemetry pipeline does. Only an
   * extension that declares exporters is sent any.
   */
  async exportTelemetry(records: TelemetryRecord[]): Promise<void> {
    if (!this.#ext.manifest.provides.exporters)
      throw new Error("sdk: the extension declares no exporter (exporters)");
    await this.#conn.call("telemetry.export", { records });
  }

  /**
   * Sends the extension one collection of the host's meter
   * (telemetry.metrics), as the host does only for an extension with the
   * telemetry.metrics permission.
   */
  async exportMetrics(metrics: Metric[]): Promise<void> {
    if (!this.#allows("telemetry.metrics"))
      throw new Error(
        "sdk: the extension lacks the telemetry.metrics permission",
      );
    await this.#conn.call("telemetry.metrics", { metrics });
  }

  /**
   * Sends the extension one batch of the host's finished spans
   * (telemetry.traces), as the host does only for an extension with the
   * telemetry.traces permission.
   */
  async exportSpans(spans: Span[]): Promise<void> {
    if (!this.#allows("telemetry.traces"))
      throw new Error(
        "sdk: the extension lacks the telemetry.traces permission",
      );
    await this.#conn.call("telemetry.traces", { spans });
  }

  /**
   * Hands the extension one of the host's named telemetry events
   * (telemetry.sink), as the host hands each to every extension with the
   * telemetry.sink permission, and returns whether it was sent: one
   * without the permission gets nothing. at defaults to the clock's now.
   */
  async sink(e: {
    scopeId?: string;
    name: string;
    at?: string;
    properties?: Record<string, unknown>;
  }): Promise<boolean> {
    if (!this.#allows("telemetry.sink")) return false;
    await this.#conn.call("telemetry.sink", {
      ...(e.scopeId ? { scope_id: e.scopeId } : {}),
      name: e.name,
      at: e.at ?? this.clock.now(),
      ...(e.properties === undefined ? {} : { properties: e.properties }),
    });
    return true;
  }

  /**
   * Asks for the extension's environment layer for a run
   * (run.environment), as the host does: an extension that doesn't
   * declare run_environment has none; files for a run with no filesDir
   * are dropped; files checkRunFiles refuses fail the call as they fail
   * the run (ProtocolError invalid); and env is what the host applies,
   * without the variables it skips (appliedEnv).
   */
  async runEnvironment(r: {
    owner: ResourceOwner;
    connection?: string;
    binding?: string;
    operations?: string[];
    access?: unknown;
    filesDir?: string;
  }): Promise<RunLayer> {
    if (!this.#ext.manifest.provides.run_environment) return {};
    const out = result(
      RunEnvironmentResult,
      "run.environment",
      await this.#conn.call("run.environment", {
        owner: r.owner,
        ...(r.connection ? { connection: r.connection } : {}),
        ...(r.binding ? { binding: r.binding } : {}),
        ...(r.operations?.length ? { operations: r.operations } : {}),
        ...(r.access !== undefined ? { access: r.access } : {}),
        ...(r.filesDir ? { files_dir: r.filesDir } : {}),
      }),
    );
    const files = r.filesDir ? out.files : undefined;
    const refused = checkRunFiles(files);
    if (refused !== undefined) throw invalid(refused);
    const env = appliedEnv(out.env);
    return {
      ...(Object.keys(env).length > 0 ? { env } : {}),
      ...(files !== undefined && Object.keys(files).length > 0
        ? { files: { ...files } }
        : {}),
    };
  }

  /**
   * Asks what a Work proposes (config.candidate), as the host does: an
   * extension that doesn't declare config_candidate, or lacks the
   * config.read permission, is never asked and has none (undefined), as is
   * a Work it proposes nothing on. A candidate whose handle the host
   * doesn't hold is refused (ProtocolError not_found), as the daemon
   * refuses to serve it; configText(handle) is the text behind one it
   * does, as the operator is served it.
   */
  async configCandidate(work: Work): Promise<Candidate | undefined> {
    if (
      !this.#ext.manifest.provides.config_candidate ||
      !this.#allows("config.read")
    )
      return undefined;
    const c = candidateOf(
      result(
        ConfigCandidateResult,
        "config.candidate",
        await this.#conn.call("config.candidate", { work }),
      ),
    );
    if (c?.handle && this.#config.text(c.handle) === undefined)
      throw new ProtocolError(
        Code.NotFound,
        "the candidate's handle is not one the host holds",
      );
    return c;
  }

  /** The config text behind a handle the host gave out, unredacted, as the operator is served it; undefined for one it doesn't hold. */
  configText(handle: string): string | undefined {
    return this.#config.text(handle);
  }

  /**
   * Runs the extension's setup flow of type (setup.run), as `open-conduit
   * init <type>` does: its setup.* callbacks are answered from o for this
   * run alone, and any quoting another run ID is refused as conflict.
   * Returns what the flow answered and what the operator saw. A flow the
   * manifest doesn't declare is refused without a call.
   */
  async setup(
    type: string,
    o: TestSetupOptions = {},
  ): Promise<{ result: SetupRunResult; record: TestSetupRecord }> {
    if (this.#ext.manifest.provides.setup?.type !== type)
      throw new Error(`sdk: the extension declares no setup ${type}`);
    const run = `setup-${++this.#calls}`;
    const session = new TestSetupSession(o);
    this.#setups.set(run, session);
    try {
      const out = result(
        SetupRunResult,
        "setup.run",
        await this.#conn.call("setup.run", {
          run,
          type,
          ...(o.args !== undefined && o.args.length > 0
            ? { args: o.args }
            : {}),
          ...(o.config === undefined
            ? {}
            : { config: Buffer.from(o.config).toString("base64") }),
          cwd: o.cwd ?? "/sdktest/work",
          state_dir: o.stateDir ?? this.stateDir,
          ...(o.dryRun ? { dry_run: true } : {}),
        }),
      );
      return { result: out, record: session.record };
    } finally {
      this.#setups.delete(run);
    }
  }

  // In-transaction and routing hooks, asked as the host asks them.

  /** The timers the extension has armed, by ID. */
  timers(): TestTimer[] {
    return [...this.#timers.values()].map((x) => ({
      ...x,
      timer: { ...x.timer },
    }));
  }

  /**
   * Fires one of the extension's armed timers, as the host does at its
   * fire_at (the clock is not moved): it asks the timer's recurrence for
   * the occurrence and the next timer (recurrence.next), checks both as
   * the runtime does, accepts the occurrence in the timer's scope and
   * re-arms the next, or drops the timer when there is none. A refused
   * answer (ProtocolError invalid, unauthorized or schema) changes
   * nothing, and the timer stays due, as an aborted firing leaves it.
   */
  async fireTimer(id: string): Promise<TestFiring> {
    const armed = this.#timers.get(id);
    if (armed === undefined)
      throw new ProtocolError(Code.NotFound, `no timer ${id} is armed`);
    const fired = armed.timer;
    const now = this.now();
    const out = result(
      RecurrenceNextResult,
      "recurrence.next",
      await this.#conn.call("recurrence.next", {
        kind: armed.kind,
        spec: armed.spec,
        fired,
        now,
      }),
    );
    const occ = out.occurrence;
    if (occ !== undefined) {
      // As extproc's adapter, then the runtime's recurrence step.
      if (
        !this.#ownFamily(occ.type) ||
        !inNamespace(this.#ext.manifest.name, occ.source ?? "", "/")
      )
        throw unauthorized("occurrence is not the extension's");
      this.#checkWrite(occ.data);
      if (
        !occ.id ||
        !occ.delivery_id ||
        occ.source !== fired.event.source ||
        (occ.causation_id && occ.causation_id !== fired.event.causation_id)
      )
        throw invalid(
          "an occurrence needs an ID and delivery ID, and keeps the timer's source and causal parent",
        );
    }
    const next = out.next;
    if (next !== undefined) {
      if (
        next.id !== fired.id ||
        !(Date.parse(next.fire_at) > Date.parse(fired.fire_at)) ||
        !(Date.parse(next.fire_at) > Date.parse(now)) ||
        next.event.id === fired.event.id ||
        (next.event.source === fired.event.source &&
          next.event.delivery_id === fired.event.delivery_id)
      )
        throw invalid(
          "the next timer keeps the timer's ID, fires later and carries a new event identity",
        );
      this.#checkTimerEvent(next.event);
    }
    const firing: TestFiring = {};
    if (occ !== undefined)
      firing.occurrence = this.#accept(armed.scopeId, occ, "").accepted;
    if (next === undefined) this.#timers.delete(id);
    else {
      const rearmed = { ...next, revision: (fired.revision ?? 0) + 1 };
      this.#timers.set(id, { ...armed, timer: rearmed });
      firing.next = rearmed;
    }
    return firing;
  }

  /**
   * Asks the extension's dependency filter whether event matches filter
   * (dependency.filter), as core does for an Event on a wait's
   * dependency. An extension that doesn't declare dependency_filter
   * matches everything, as core matches without a filter; one that
   * refuses the call (unreadable or undeclared) does not match.
   */
  async dependencyFilter(filter: Payload, event: Event): Promise<boolean> {
    if (!this.#ext.manifest.provides.dependency_filter) return true;
    try {
      return result(
        DependencyFilterResult,
        "dependency.filter",
        await this.#conn.call("dependency.filter", { filter, event }),
      ).match;
    } catch (err) {
      if (
        err instanceof ProtocolError &&
        (err.code === Code.Schema ||
          err.code === Code.Undeclared ||
          err.code === Code.NotFound)
      )
        return false;
      throw err;
    }
  }

  /**
   * Asks the extension's operation gate about a call to another
   * extension's operation (operation.gate), as the toolbelt does:
   * undefined lets it through, a plan parks the caller. An extension
   * without the declaration or the operation.gate permission is never
   * asked, nor about a call outside its scopes. The host fails closed: an
   * OperationError reaches the caller as it is, and anything else (a
   * protocol error, an unreadable plan) refuses the call as gate_failed.
   */
  async gate(call: {
    operation: string;
    owner: string;
    input?: Payload;
    authority?: Partial<Authority>;
    capability?: string;
    wants?: string;
  }): Promise<WaitPlan | undefined> {
    if (
      !this.#ext.manifest.provides.operation_gate ||
      !this.#allows("operation.gate")
    )
      return undefined;
    const a = this.#authority(call.authority ?? {});
    if (!this.#scopes.has(a.scope_id)) return undefined;
    try {
      const out = result(
        OperationGateResult,
        "operation.gate",
        await this.#conn.call("operation.gate", {
          operation: call.operation,
          owner: call.owner,
          authority: a,
          input: call.input ?? { data: {} },
          ...(call.capability ? { capability: call.capability } : {}),
          ...(call.wants ? { wants: call.wants } : {}),
        }),
      );
      if (out.wait !== undefined) this.#checkWrite(out.wait.output);
      return out.wait;
    } catch (err) {
      if (err instanceof OperationError) throw err;
      throw new OperationError(
        "gate_failed",
        `${this.#ext.manifest.name} could not decide whether this call may proceed, so it was refused`,
      );
    }
  }

  /**
   * Asks the extension's start gate about a Work's first attempt
   * (work.admit), as the runtime does: undefined lets the start through,
   * a hold holds the Work until host.settleHold settles it (holds()). An
   * extension without the declaration or the work.start_gate permission
   * is never asked, nor about Work outside its scopes; what it throws
   * refuses the start for now.
   */
  async admit(call: {
    work: Work;
    binding?: string;
    event: Event;
  }): Promise<{ reason: string } | undefined> {
    if (
      !this.#ext.manifest.provides.start_gate ||
      !this.#allows("work.start_gate") ||
      !this.#scopes.has(call.work.scope_id)
    )
      return undefined;
    const out = result(
      WorkAdmitResult,
      "work.admit",
      await this.#conn.call("work.admit", {
        work: call.work,
        binding: call.binding ?? "sdktest",
        event: call.event,
      }),
    );
    if (out.hold === undefined) return undefined;
    const reason = out.hold.reason ?? "";
    this.#holds.set(call.work.id, reason);
    if (!this.#works.some((w) => w.id === call.work.id))
      this.#works.push(call.work);
    return { reason };
  }

  /** The Work the extension's start gate holds now, by ID, with each hold's reason. */
  holds(): Record<string, string> {
    return Object.fromEntries(this.#holds);
  }

  /** How each hold the extension settled ended, by Work ID: "admitted" or "cancelled". */
  settled(): Record<string, string> {
    return Object.fromEntries(this.#settled);
  }

  /** The Work the extension cancelled (work.cancel), by ID, with each reason. */
  cancelled(): Record<string, string> {
    return Object.fromEntries(this.#cancelled);
  }

  /**
   * Resolves a wait target of kind in a scope through the extension
   * (target.resolve), as the host does: only a kind it declares, only in
   * its scopes, and nothing when it answers a type that isn't one of its
   * families or the call fails.
   */
  async resolveTarget(
    scopeId: string,
    kind: string,
    name: string,
  ): Promise<{ key: Key; types: string[] } | undefined> {
    if (
      !(this.#ext.manifest.provides.targets ?? []).includes(kind) ||
      !this.#scopes.has(scopeId)
    )
      return undefined;
    let out: Infer<typeof TargetResolveResult>;
    try {
      out = result(
        TargetResolveResult,
        "target.resolve",
        await this.#conn.call("target.resolve", {
          scope_id: scopeId,
          kind,
          name,
        }),
      );
    } catch {
      return undefined;
    }
    const types = out.types ?? [];
    if (!out.ok || !types.every((x) => this.#ownFamily(x))) return undefined;
    return { key: out.key, types };
  }

  /**
   * Tells the extension an execution's container segment ended
   * (segment.ended), and waits for it, though the host doesn't: what it
   * throws is returned rather than thrown, as the host ignores it. An
   * extension without segment_end is never told.
   */
  async segmentEnded(executionId: string): Promise<unknown> {
    if (!this.#ext.manifest.provides.segment_end) return undefined;
    try {
      await this.#conn.call("segment.ended", { execution_id: executionId });
      return undefined;
    } catch (err) {
      return err;
    }
  }

  /**
   * Tells the extension that ended Work was erased (work.erased), as the host
   * does, and returns the keys it says its Events about the Work are on:
   * undefined for an extension without work_erased, which is never told. What
   * it throws rejects, as it has the host tell it again.
   */
  async workErased(erased: {
    workId: string;
    scopeId: string;
    keys?: Key[];
    executionIds?: string[];
  }): Promise<Key[] | undefined> {
    if (!this.#ext.manifest.provides.work_erased) return undefined;
    const answer = await this.#conn.call("work.erased", {
      work_id: erased.workId,
      scope_id: erased.scopeId,
      ...(erased.keys ? { keys: erased.keys } : {}),
      ...(erased.executionIds ? { execution_ids: erased.executionIds } : {}),
    });
    return result(WorkErasedResult, "work.erased", answer).events_on ?? [];
  }

  /**
   * Renders an Event for an agent's prompt through the extension
   * (event.render), as the host does: undefined, the host's generic
   * rendering, for an extension without render, an Event of a family it
   * doesn't own or a payload it can't read, a failed call, or no answer.
   */
  async render(event: Event): Promise<string | undefined> {
    if (!this.#ext.manifest.provides.render || !this.#ownFamily(event.type))
      return undefined;
    try {
      this.#checkWrite(event.data);
      const out = result(
        EventRenderResult,
        "event.render",
        await this.#conn.call("event.render", { event }),
      );
      return out.ok ? (out.text ?? "") : undefined;
    } catch {
      return undefined;
    }
  }

  /**
   * What the extension says of an Event in work's history (event.describe),
   * as the host asks: undefined, shown by its type, for an extension without
   * describe_events, a family it doesn't own, or a failed call.
   */
  async describe(
    event: Event,
    work: Work,
  ): Promise<EventDescription | undefined> {
    if (
      !this.#ext.manifest.provides.describe_events ||
      !this.#ownFamily(event.type)
    )
      return undefined;
    try {
      this.#checkWrite(event.data);
      const out = result(
        EventDescribeResult,
        "event.describe",
        await this.#conn.call("event.describe", { work, events: [event] }),
      );
      return out.descriptions?.find((d) => d.event_id === event.id);
    } catch {
      return undefined;
    }
  }

  #checkTimerEvent(e: Event): void {
    if (
      !this.#ownFamily(e.type) ||
      !inNamespace(this.#ext.manifest.name, e.source ?? "", "/")
    )
      throw unauthorized("timer event is not the extension's");
    this.#checkWrite(e.data);
    if (!e.id || !e.delivery_id)
      throw invalid("a timer's Event needs an ID and a delivery ID");
  }

  #allows(permission: string): boolean {
    return this.#ext.manifest.permissions?.includes(permission) ?? false;
  }

  // What the extension wrote.

  /** The items the extension declared it opened, in order. */
  opened(): Opened[] {
    return [...this.#opened];
  }

  /** A KV value, or undefined. */
  kv(namespace: string, key: string): Uint8Array | undefined {
    return this.#kv.get(namespace)?.get(key);
  }

  /** A KV value as UTF-8 text, or undefined. */
  kvText(namespace: string, key: string): string | undefined {
    const v = this.kv(namespace, key);
    return v === undefined ? undefined : new TextDecoder().decode(v);
  }

  /** Every accepted Event, in order, seeded ones included. */
  events(): AcceptedEvent[] {
    return this.#events.map((e) => e.accepted);
  }

  /** The sources the last configure registered. */
  sources(): SourceDecl[] {
    return [...this.#sources.values()];
  }

  /** Committed artifacts, in order. */
  artifacts(): TestArtifact[] {
    return [...this.#artifacts];
  }

  /**
   * Holds data as a file the caller sent, as the toolbelt would after the
   * os client sent a file_path: put the file it returns in an operation's
   * input as `file`, and the extension may read it (Host.readArtifact)
   * while it serves that call.
   */
  file(
    name: string,
    mediaType: string,
    data: Uint8Array | string,
  ): ToolbeltFile {
    const content =
      typeof data === "string" ? new TextEncoder().encode(data) : data;
    const sha256 = createHash("sha256").update(content).digest("hex");
    const ref = {
      id: `file-${this.#files.size + 1}`,
      size: content.length,
      media_type: mediaType,
      sha256,
    };
    this.#files.set(ref.id, { ref, mediaType, data: content, name });
    return { ...ref, name };
  }

  /** The content of a file the caller holds: one it sent, or one handed back. */
  fileData(file: { id: string }): Uint8Array | undefined {
    return this.#files.get(file.id)?.data;
  }

  /** The progress line wait.progress last set for a Work ("" for none). */
  progress(workId: string): string {
    return this.#progress.get(workId) ?? "";
  }

  /** The telemetry events the extension captured (telemetry.capture), in order, each at the time the host recorded. */
  captured(): TelemetryEvent[] {
    return this.#captured.map((e) => ({ ...e }));
  }

  /** The secret.resolve calls the extension has made, in order: a webhook delivery's secret is resolved to check it (delivery). */
  secretResolves(): SecretResolveParams[] {
    return this.#secretResolves.map((p) => ({ ...p }));
  }

  // Serving the extension's calls.

  #authority(a: Partial<Authority>): Authority {
    const scope = a.scope_id ?? [...this.#scopes][0] ?? "";
    const execution = a.execution_id ?? "sdktest-execution";
    return {
      scope_id: scope,
      work_id: a.work_id ?? "sdktest-work",
      execution_id: execution,
      lease: a.lease ?? { execution_id: execution, owner: "sdktest", epoch: 1 },
      expires_at:
        a.expires_at ??
        new Date(new Date(this.now()).getTime() + 3_600_000).toISOString(),
      operations:
        a.operations ??
        (this.#ext.manifest.provides.operations ?? []).map((d) => d.name),
      event_types:
        a.event_types ??
        (this.#ext.manifest.provides.families ?? []).map((f) => f.type),
      ...(a.trigger_id ? { trigger_id: a.trigger_id } : {}),
      ...(a.connection ? { connection: a.connection } : {}),
      ...(a.access !== undefined ? { access: a.access } : {}),
      ...(a.work_kinds ? { work_kinds: a.work_kinds } : {}),
    };
  }

  async #emit(a: Authority, plan: EmitPlan): Promise<OperationOut> {
    const e = plan.event;
    if (!(a.event_types ?? []).includes(e.type) || !this.#ownFamily(e.type))
      throw new ProtocolError(Code.Undeclared, "family not declared");
    if (
      e.id ||
      e.source ||
      e.causation_id ||
      e.work_id ||
      e.execution_id ||
      e.received_at
    )
      throw unauthorized(
        "the host assigns an emission's identity, source and causation",
      );
    if (!e.delivery_id) throw invalid("an emission needs a delivery ID");
    this.#checkWrite(e.data);
    const event: Event = {
      ...e,
      id: `emit/${digest(`${a.execution_id}\x00${e.delivery_id}`)}`,
      source: `execution/${a.execution_id}`,
      work_id: a.work_id,
      execution_id: a.execution_id,
    };
    const { accepted, added } = this.#accept(
      a.scope_id,
      event,
      plan.cause || a.trigger_id || "",
    );
    const info = this.#causal.get(accepted.event.id ?? "")!;
    const out: OperationOut = { output: undefined, event: accepted, added };
    if (!plan.commit_id) return out;
    const commit = result(
      EmitCommit,
      "emit.commit",
      await this.#conn.call("emit.commit", {
        commit_id: plan.commit_id,
        emitted: { event: accepted, added, root: info.root, depth: info.depth },
      }),
    );
    for (const r of commit.records ?? [])
      this.#ownNamespace(r.namespace, r.key);
    if (added)
      for (const r of commit.records ?? [])
        this.#put(r.namespace, r.key, bytes(r.value));
    out.output = commit.output.data;
    return out;
  }

  async #handle(
    method: string,
    raw: unknown,
    _signal: AbortSignal,
  ): Promise<unknown> {
    switch (method) {
      case "kv.get": {
        const p = params(KVGetParams, raw);
        this.#ownNamespace(p.namespace, p.key);
        const v = this.kv(p.namespace, p.key);
        return v === undefined
          ? { found: false, entry: { key: "", value: null, version: "" } }
          : {
              found: true,
              entry: { key: p.key, value: base64(v), version: kvVersion(v) },
            };
      }
      case "kv.list": {
        const p = params(KVListParams, raw);
        this.#ownNamespace(p.namespace, "-");
        const entries = [...(this.#kv.get(p.namespace) ?? new Map()).entries()]
          .filter(([k]) => k.startsWith(p.prefix ?? ""))
          .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
          .map(([key, v]) => ({
            key,
            value: base64(v),
            version: kvVersion(v),
          }));
        if (!p.paged) return { entries };
        const after = p.after ?? "";
        const rest = entries.filter((e) => after === "" || e.key > after);
        let size = 0;
        for (const [i, e] of rest.entries()) {
          size += 6 * Buffer.byteLength(e.key) + e.value.length + 128;
          if (i > 0 && size > MaxKVPageBytes)
            return { entries: rest.slice(0, i), next: rest[i - 1]?.key };
        }
        return { entries: rest };
      }
      case "kv.commit": {
        const p = params(KVCommitParams, raw);
        this.#checkBatch(p.checks ?? [], p.puts ?? [], p.deletes ?? []);
        const lease = this.#o.ignoreLeases ? undefined : p.lease;
        if (lease === undefined) {
          if (
            (p.puts?.length ?? 0) +
              (p.deletes?.length ?? 0) +
              (p.opened?.length ?? 0) ===
            0
          )
            throw invalid("empty batch");
        } else if (
          !this.#o.leases?.some(
            (l) =>
              l.execution_id === lease.execution_id &&
              l.owner === lease.owner &&
              l.epoch === lease.epoch,
          )
        )
          throw new ProtocolError(Code.LeaseLost, "the lease is not held");
        for (const k of (p.opened ?? []).flatMap((o) => o.keys ?? []))
          if (!inNamespace(this.#ext.manifest.name, k.source, "/"))
            throw unauthorized(
              `source ${k.source} is not owned by ${this.#ext.manifest.name}`,
            );
        this.#checks(p.checks ?? []);
        this.#apply(p.puts ?? [], p.deletes ?? []);
        this.#opened.push(...(p.opened ?? []));
        return { opened: (p.opened ?? []).map(() => ({})) };
      }
      case "event.accept":
        return this.#eventAccept(params(EventAcceptParams, raw));
      case "ingress.deliver":
        return this.#deliver(params(IngressDeliverParams, raw));
      case "secret.resolve": {
        const p = params(SecretResolveParams, raw);
        if (p.delivery && (p.binding || p.probe_grant))
          throw invalid(
            "delivery goes with neither a binding nor a probe grant",
          );
        this.#secretResolves.push(p);
        if (p.probe_grant) {
          // A probe run's grant reads its one connection and the secrets the run was given, until it ends.
          const g = this.#probeGrants.get(p.probe_grant);
          if (g !== undefined && !p.connection) {
            if (p.names.some((n) => !(n in g.given)))
              throw unauthorized("the running probe wasn't given this secret");
            return {
              values: Object.fromEntries(p.names.map((n) => [n, g.given[n]])),
            };
          }
          if (
            g === undefined ||
            g.scopeId !== p.scope_id ||
            g.connection !== p.connection
          )
            throw unauthorized("no such probe grant");
          return {
            values: Object.fromEntries(
              p.names.filter((n) => n in g.values).map((n) => [n, g.values[n]]),
            ),
          };
        }
        if (!this.#scopes.has(p.scope_id))
          throw unauthorized("scope is not configured for this extension");
        let values: Record<string, string> | undefined;
        if (p.connection) {
          values = this.#o.connectionSecrets?.find(
            (c) => c.scopeId === p.scope_id && c.connection === p.connection,
          )?.values;
          if (values === undefined)
            throw unauthorized(
              "connection is not bound to the extension in the scope",
            );
        } else if (p.binding) {
          values = this.#o.bindingSecrets?.find(
            (b) => b.scopeId === p.scope_id && b.binding === p.binding,
          )?.values;
          if (values === undefined)
            throw unauthorized(
              "binding's executor is not one of the extension's in the scope",
            );
        } else values = this.#o.secrets?.[p.scope_id] ?? {};
        return {
          values: Object.fromEntries(
            p.names.filter((n) => n in values).map((n) => [n, values[n]]),
          ),
        };
      }
      case "secret.keep": {
        const p = params(SecretKeepParams, raw);
        if (this.#o.takenSecrets?.includes(p.name))
          throw new ProtocolError(
            Code.Conflict,
            "the name is another stored secret's",
          );
        if (p.name === "" || p.value === "")
          throw invalid("a kept secret has a name and a value");
        this.keptSecrets.set(p.name, p.value);
        return {};
      }
      case "secret.kept": {
        const p = params(SecretKeptParams, raw);
        const value = this.keptSecrets.get(p.name);
        if (value === undefined)
          throw new ProtocolError(
            Code.NotFound,
            "the extension keeps no secret of that name",
          );
        return { value };
      }
      case "secret.drop":
        this.keptSecrets.delete(params(SecretKeptParams, raw).name);
        return {};
      case "secret.unresolved": {
        const p = params(SecretUnresolvedParams, raw);
        if (!this.#scopes.has(p.scope_id))
          throw unauthorized("scope is not configured for this extension");
        const b = this.#o.unresolvedBindingSecrets?.find(
          (u) => u.scopeId === p.scope_id && u.binding === p.binding,
        );
        if (b === undefined)
          throw unauthorized(
            "no route of the extension's binds the binding in the scope",
          );
        return { secrets: b.secrets };
      }
      case "state.events":
      case "state.work_events": {
        const p = params(StateParams, raw);
        const limit =
          p.limit && p.limit > 0 && p.limit <= 1000 ? p.limit : 1000;
        const selected =
          method === "state.work_events" && !p.id
            ? []
            : this.#events
                .filter(
                  (e) =>
                    e.accepted.sequence > (p.after ?? 0) &&
                    this.#scopes.has(e.scopeId) &&
                    (method === "state.events"
                      ? (!p.type || e.accepted.event.type === p.type) &&
                        (!p.source || e.accepted.event.source === p.source) &&
                        (!p.scopes || p.scopes.includes(e.scopeId)) &&
                        (!p.correlation ||
                          (e.accepted.event.correlation_key?.source ===
                            p.correlation.source &&
                            e.accepted.event.correlation_key.external_id ===
                              p.correlation.external_id))
                      : e.accepted.event.work_id === p.id ||
                        e.accepted.routed_work_id === p.id),
                )
                .slice(0, limit)
                .map((e) => ({ ...e.accepted, scope_id: e.scopeId }));
        if (!p.paged) return selected;
        const { rows, last } = fill(selected, limit);
        return { events: rows, ...(last ? { next: last.sequence } : {}) };
      }
      case "state.works":
        return this.#worksAnswer(params(StateParams, raw));
      case "state.retry": {
        const p = params(StateParams, raw);
        const w = this.#works.find(
          (x) => x.id === p.id && this.#scopes.has(x.scope_id),
        );
        if (w === undefined)
          throw new ProtocolError(Code.NotFound, "not found");
        return this.#o.retries?.[w.id] ?? null;
      }
      case "state.hold": {
        const p = params(StateParams, raw);
        const w = this.#works.find(
          (x) => x.id === p.id && this.#scopes.has(x.scope_id),
        );
        if (w === undefined)
          throw new ProtocolError(Code.NotFound, "not found");
        return this.#o.holds?.[w.id] ?? null;
      }
      case "state.start_delay": {
        const p = params(StateParams, raw);
        const w = this.#works.find(
          (x) => x.id === p.id && this.#scopes.has(x.scope_id),
        );
        if (w === undefined)
          throw new ProtocolError(Code.NotFound, "not found");
        return this.#o.startDelays?.[w.id] ?? null;
      }
      case "state.pending": {
        const p = params(StateParams, raw);
        const w = this.#works.find(
          (x) => x.id === p.id && this.#scopes.has(x.scope_id),
        );
        if (w === undefined)
          throw new ProtocolError(Code.NotFound, "not found");
        return this.#o.pending?.[w.id] ?? [];
      }
      case "execution.persist_recovery": {
        const p = params(PersistRecoveryParams, raw);
        const run = this.#runs.get(p.run_id);
        if (run === undefined)
          throw new ProtocolError(Code.NotFound, "unknown run");
        if (run.persist === undefined)
          throw new ProtocolError(Code.Unsupported, "no persistence");
        try {
          await run.persist(p.state);
        } catch (err) {
          run.err = err;
          throw new ProtocolError(Code.Conflict, "persistence refused");
        }
        return {};
      }
      case "execution.answered": {
        const run = this.#runs.get(params(ExecutionAnsweredParams, raw).run_id);
        if (run === undefined)
          throw new ProtocolError(Code.Conflict, "unknown run");
        run.answered?.();
        return {};
      }
      case "executor.known": {
        const p = params(ExecutorKnownParams, raw);
        const known = this.#sweeps.get(p.sweep);
        if (known === undefined)
          throw new ProtocolError(Code.NotFound, "unknown sweep");
        if (p.executions.length > 256)
          throw invalid("more than MaxKnownBatch executions");
        const got = new Set(await known(p.executions));
        return { known: p.executions.filter((id) => got.has(id)) };
      }
      case "resource.acquire":
      case "resource.lookup": {
        const run = params(
          t.object({ run_id: t.string() }, { open: true }),
          raw,
        );
        if (!this.#runs.has(run.run_id))
          throw new ProtocolError(Code.NotFound, "unknown run");
        const r = this.#o.resources;
        const got =
          method === "resource.acquire"
            ? r?.acquire?.(params(ResourceAcquireParams, raw))
            : r?.lookup?.(params(ResourceLookupParams, raw).ref);
        if (got === undefined)
          throw new ProtocolError(
            Code.ResourceNotFound,
            "the binding declares no resource provider",
          );
        return { resource: got };
      }
      case "sandbox.plan":
      case "sandbox.adopt":
      case "container.launch":
      case "container.adopt":
      case "container.reattach":
        return this.#confine(method, raw);
      case "provider.owner_status": {
        const p = params(OwnerStatusParams, raw);
        const status = this.#reconciles.get(p.reconcile);
        if (status === undefined)
          throw new ProtocolError(
            Code.Conflict,
            "no provider call in progress under that ID",
          );
        const st = await status(p.owner);
        return {
          known: st.known ?? false,
          execution_done: st.executionDone ?? false,
          execution_succeeded: st.executionSucceeded ?? false,
          work_done: st.workDone ?? false,
          work_succeeded: st.workSucceeded ?? false,
          ...(st.mounts?.length ? { mounts: st.mounts } : {}),
          ...(st.siteLeaving ? { site_leaving: true } : {}),
        };
      }
      case "provider.step": {
        const p = params(ProviderStepParams, raw);
        const at = this.#stepCalls.get(p.call);
        if (at === undefined || at.type !== p.type)
          throw new ProtocolError(
            Code.Conflict,
            "no provider.acquire in progress under that call",
          );
        at.steps.push(p.step);
        return {};
      }
      case "site.run": {
        const p = params(SiteRunParams, raw);
        const declared = this.#ext.manifest.provides.resources?.some(
          (r) => r.type === p.type && r.sites,
        );
        if (!declared)
          throw new ProtocolError(
            Code.Unauthorized,
            "the extension declares no resource type with sites by that name",
          );
        let id = p.site ?? "";
        if (p.call) {
          const at = this.#siteCalls.get(p.call);
          if (at === undefined || at.type !== p.type)
            throw new ProtocolError(
              Code.Conflict,
              "no provider.acquire, provider.refresh or provider.read in progress under that call",
            );
          if (id !== "" && id !== at.site)
            throw new ProtocolError(
              Code.Unauthorized,
              "the call's acquisition is at another site",
            );
          id = at.site;
        } else if (id === "")
          throw new ProtocolError(
            Code.Invalid,
            "site.run names no call and no site",
          );
        const site = this.#o.sites?.[id];
        if (site === undefined)
          throw new ProtocolError(Code.SiteUnavailable, "no such site");
        return siteAnswer(await site(siteGiven(p.command)));
      }
      case "site.store_run": {
        const p = params(SiteStoreRunParams, raw);
        const at = this.#siteCalls.get(p.call);
        if (at === undefined || at.type !== p.type)
          throw new ProtocolError(
            Code.Conflict,
            "no provider.acquire in progress under that call",
          );
        const store = this.#o.stores?.[at.site];
        const site = this.#o.sites?.[at.site];
        if (store === undefined || site === undefined)
          throw new ProtocolError(Code.SiteUnavailable, "it has no store");
        const from = await store({
          ...siteGiven(p.command.from),
          key: p.command.key,
        });
        if (p.command.to === undefined) return { from: siteAnswer(from) };
        const { stdout, ...rest } = from;
        if (from.exitCode !== 0) return { from: siteAnswer(rest) };
        const to = await site({
          ...siteGiven(p.command.to),
          stdin: toBytes(stdout ?? ""),
        });
        return { from: siteAnswer(rest), to: siteAnswer(to) };
      }
      case "tunnel.url": {
        const p = params(TunnelURLParams, raw);
        const publish = this.#tunnelRuns.get(p.run);
        if (publish === undefined)
          throw new ProtocolError(
            Code.Conflict,
            "no tunnel.run in progress under that ID",
          );
        // Webhooks are pointed at it: only what a public_url could be.
        if (p.url !== "" && !checkPublicURL(p.url)) {
          publish(p.url, true);
          throw new ProtocolError(
            Code.Invalid,
            "a public URL is an http(s) URL with a host and no credentials",
          );
        }
        publish(p.url, false);
        return {};
      }
      case "config.base":
      case "config.edit":
      case "config.validate":
      case "config.trace":
        // As the host's catalogue refuses config.* without the permission.
        if (!this.#allows("config.read"))
          throw new ProtocolError(
            Code.Undeclared,
            `${method} needs the config.read permission`,
          );
        return this.#config.serve(method, raw);
      case "setup.print":
      case "setup.prompt":
      case "setup.choose":
      case "setup.open_url":
      case "setup.store_secret":
      case "setup.look_path":
      case "setup.run_command": {
        const p = params(t.object({ run: t.string() }, { open: true }), raw);
        const session = this.#setups.get(p.run);
        if (session === undefined)
          throw new ProtocolError(
            Code.Conflict,
            "no setup run in progress under that ID",
          );
        return session.serve(method, raw);
      }
      case "telemetry.capture": {
        // As the host's catalogue and extproc's capture check it.
        if (!this.#allows("telemetry.capture"))
          throw new ProtocolError(
            Code.Undeclared,
            "telemetry.capture needs the telemetry.capture permission",
          );
        const p = params(
          t.object(
            {
              scope_id: t.optional(t.string()),
              name: t.string(),
              at: t.optional(t.string()),
              properties: t.optional(t.record(t.any())),
            },
            { open: true },
          ),
          raw,
        );
        if (p.scope_id && !this.#scopes.has(p.scope_id))
          throw new ProtocolError(
            Code.Unauthorized,
            "scope is not configured for this extension",
          );
        if (
          p.name === "" ||
          Buffer.byteLength(p.name, "utf8") > 128 ||
          /[\0\n]/.test(p.name)
        )
          throw invalid("an event name of at most 128 bytes");
        if (p.properties !== undefined && "scope" in p.properties)
          throw invalid("the scope goes in scope_id, not the properties");
        if (
          Buffer.byteLength(JSON.stringify(p.properties ?? null), "utf8") >
          64 << 10
        )
          throw invalid("properties of at most 64 KiB");
        const zero = p.at === undefined || p.at.startsWith("0001-01-01");
        this.#captured.push({
          ...(p.scope_id ? { scope_id: p.scope_id } : {}),
          name: p.name,
          at: zero ? this.clock.now() : p.at!,
          ...(p.properties === undefined ? {} : { properties: p.properties }),
        });
        return {};
      }
      case "timer.arm": {
        const p = params(TimerArmParams, raw);
        if (!this.#scopes.has(p.scope_id))
          throw unauthorized("scope is not configured for this extension");
        if (!(this.#ext.manifest.provides.recurrences ?? []).includes(p.kind))
          throw new ProtocolError(Code.Undeclared, "recurrence not declared");
        this.#checkTimerEvent(p.timer.event);
        if (p.timer.event.causation_id)
          throw invalid("a recurring timer's Event has no causal parent");
        if (p.spec === undefined || p.spec === null)
          throw invalid("a recurrence spec is a JSON value");
        if (Buffer.byteLength(JSON.stringify(p.spec), "utf8") > 64 << 10)
          throw invalid("a recurrence spec of at most 64 KiB");
        const old = this.#timers.get(p.timer.id);
        if (
          (old?.timer.revision ?? 0) !== p.expected ||
          (old === undefined && p.expected !== 0)
        )
          throw new ProtocolError(Code.Conflict, "timer revision changed");
        this.#timers.set(p.timer.id, {
          scopeId: p.scope_id,
          timer: { ...p.timer, revision: p.expected + 1 },
          kind: p.kind,
          spec: p.spec,
        });
        return {};
      }
      case "timer.cancel": {
        const p = params(TimerCancelParams, raw);
        const old = this.#timers.get(p.id);
        if (old === undefined) return {};
        if (!this.#ownFamily(old.timer.event.type))
          throw unauthorized("timer is not the extension's");
        if ((old.timer.revision ?? 0) !== p.expected)
          throw new ProtocolError(Code.Conflict, "timer revision changed");
        this.#timers.delete(p.id);
        return {};
      }
      case "work.cancel": {
        const p = params(WorkCancelParams, raw);
        const w = this.#works.find((x) => x.id === p.work_id);
        if (w === undefined)
          throw new ProtocolError(Code.NotFound, "no such Work");
        if (
          !(this.#ext.manifest.provides.work_kinds ?? []).some(
            (k) => k.kind === w.kind,
          )
        )
          throw unauthorized("work is not of the extension's kinds");
        if (p.expected !== 0 && p.expected !== w.revision)
          throw new ProtocolError(Code.Conflict, "work revision changed");
        if (!this.#cancelled.has(w.id)) this.#cancelled.set(w.id, p.reason);
        return { event_id: `sdktest-cancel/${w.id}` };
      }
      case "work.settle_hold": {
        if (!this.#allows("work.start_gate"))
          throw new ProtocolError(
            Code.Undeclared,
            "work.settle_hold needs the work.start_gate permission",
          );
        const p = params(WorkSettleHoldParams, raw);
        // As Control.SettleGateHold: idempotent per key, a key reused
        // for another Work a conflict, and a Work the gate doesn't hold
        // (never held, or settled under another key) not_found, as the
        // host answers it.
        const prior = this.#settleKeys.get(p.key);
        if (prior !== undefined) {
          if (prior.work !== p.work_id)
            throw new ProtocolError(
              Code.Conflict,
              "the key settled another Work",
            );
          return { event_id: prior.event };
        }
        if (!this.#holds.has(p.work_id))
          throw new ProtocolError(
            Code.NotFound,
            "the Work is not held by this extension's start gate",
          );
        const id = `sdktest-settle/${p.key}`;
        this.#settleKeys.set(p.key, { work: p.work_id, event: id });
        this.#holds.delete(p.work_id);
        this.#settled.set(p.work_id, p.admit ? "admitted" : "cancelled");
        if (!p.admit) this.#cancelled.set(p.work_id, p.reason ?? "");
        return { event_id: id };
      }
      case "event.render_owned": {
        const p = params(EventRenderOwnedParams, raw);
        const text = this.#o.renderOwned?.(p.event);
        return text === undefined ? { ok: false } : { text, ok: true };
      }
      case "wait.target": {
        const p = params(TargetResolveParams, raw);
        if (!this.#scopes.has(p.scope_id))
          throw unauthorized("scope is not configured for this extension");
        const fn = this.#o.waitTargets;
        if (fn === undefined)
          throw new ProtocolError(Code.Unsupported, "wait.target");
        const found = fn(p.scope_id, p.kind, p.name);
        return found === undefined
          ? { key: { source: "", external_id: "" }, ok: false }
          : { key: found.key, types: found.types, ok: true };
      }
      case "scope.authorize": {
        const p = params(ScopeAuthorizeParams, raw);
        if (!this.#scopes.has(p.from))
          throw unauthorized("scope is not configured for this extension");
        if (p.kind !== "read" && p.kind !== "file")
          throw invalid("kind is read or file");
        const fn = this.#o.authorize;
        if (fn === undefined)
          throw new ProtocolError(Code.Unsupported, "scope.authorize");
        const reason = fn(p.kind, p.from, p.to);
        return reason === undefined
          ? { allowed: true }
          : { allowed: false, reason };
      }
      case "action.list":
      case "request.list":
      case "action.submit":
        return this.#act(method, raw);
      case "wait.progress": {
        const p = params(
          t.object(
            { work_id: t.string(), progress: t.string() },
            { open: true },
          ),
          raw,
        );
        this.#progress.set(p.work_id, p.progress);
        return {};
      }
      case "artifact.read": {
        const p = params(ArtifactReadParams, raw);
        if (p.offset < 0 || p.length <= 0 || p.length > MaxChunkBytes)
          throw new ProtocolError(
            Code.Invalid,
            "read 1 to MaxChunkBytes bytes from a non-negative offset",
          );
        const held = this.#files.get(p.artifact.id);
        if (held === undefined || !this.#reading.has(p.artifact.id))
          throw new ProtocolError(
            Code.Unauthorized,
            "artifact.read reads only a file a call the extension is serving names",
          );
        if (
          p.artifact.size !== held.ref.size ||
          (p.artifact.media_type ?? "") !== (held.ref.media_type ?? "") ||
          (p.artifact.sha256 !== undefined &&
            p.artifact.sha256 !== held.ref.sha256)
        )
          throw new ProtocolError(
            Code.Invalid,
            "the artifact reference doesn't match the file the call names",
          );
        if (p.offset > held.ref.size)
          throw new ProtocolError(
            Code.Invalid,
            "offset is past the file's end",
          );
        const end = Math.min(p.offset + p.length, held.ref.size);
        return {
          chunk: Buffer.from(held.data.subarray(p.offset, end)).toString(
            "base64",
          ),
          eof: end === held.ref.size,
        };
      }
      case "artifact.create": {
        const p = params(
          t.object({ media_type: t.string() }, { open: true }),
          raw,
        );
        const id = `writer-${++this.#calls}`;
        this.#writers.set(id, { mediaType: p.media_type, chunks: [] });
        return { writer: id };
      }
      case "artifact.write":
      case "artifact.commit":
      case "artifact.abort": {
        const p = params(
          t.object(
            { writer: t.string(), chunk: t.optional(t.string()) },
            { open: true },
          ),
          raw,
        );
        const w = this.#writers.get(p.writer);
        if (w === undefined)
          throw new ProtocolError(Code.NotFound, "unknown writer");
        if (method === "artifact.write") {
          w.chunks.push(bytes(p.chunk));
          return {};
        }
        this.#writers.delete(p.writer);
        if (method === "artifact.abort") return {};
        const data = new Uint8Array(Buffer.concat(w.chunks));
        const sha256 = createHash("sha256").update(data).digest("hex");
        const ref = {
          id: `artifact-${this.#artifacts.length + 1}`,
          size: data.length,
          media_type: w.mediaType,
          sha256,
        };
        this.#artifacts.push({ ref, mediaType: w.mediaType, data });
        return ref;
      }
    }
    throw new ProtocolError(
      Code.Unsupported,
      `${method} is not served by the test host`,
    );
  }

  #act(method: string, raw: unknown): unknown {
    // As the host's permission catalogue checks it.
    if (!this.#allows("action.submit"))
      throw new ProtocolError(
        Code.Undeclared,
        `${method} needs the action.submit permission`,
      );
    const a = this.#o.actions;
    if (method === "action.list") {
      const p = params(ActionListParams, raw);
      if (!this.#scopes.has(p.scope_id))
        throw unauthorized("scope is not configured for this extension");
      if (a?.offers === undefined)
        throw new ProtocolError(Code.Unsupported, "action.list");
      return { actions: a.offers(p.scope_id, p.work_id ?? "") };
    }
    if (method === "request.list") {
      const p = params(RequestListParams, raw);
      if (!this.#scopes.has(p.scope_id))
        throw unauthorized("scope is not configured for this extension");
      if (a?.requests === undefined)
        throw new ProtocolError(Code.Unsupported, "request.list");
      return { requests: a.requests(p.scope_id, p.work_id) };
    }
    const p = params(ActionSubmitParams, raw);
    if (!this.#scopes.has(p.scope_id))
      throw unauthorized("scope is not configured for this extension");
    if (a?.submit === undefined)
      throw new ProtocolError(Code.Unsupported, "action.submit");
    const name = this.#ext.manifest.name;
    const r = a.submit({
      scopeId: p.scope_id,
      workId: p.work_id ?? "",
      provider: p.provider ?? "",
      action: p.action,
      input: p.input ?? "",
      caller: { kind: name, id: p.caller },
      key: p.key,
    });
    const { accepted, added } = this.#accept(
      p.scope_id,
      {
        source: "sdktest.actions",
        delivery_id: `${name}/${p.key}`,
        ...r.event,
      },
      "",
    );
    return {
      event: accepted,
      added,
      ...(r.message ? { message: r.message } : {}),
    };
  }

  #worksAnswer(p: StateParams): Work[] | WorksPage {
    if (!p.paged) return this.#queryWorks(p);
    const limit = p.limit ? Math.min(p.limit, MaxWorksPage) : MaxWorksPage;
    const { rows, last } = fill(this.#queryWorks({ ...p, limit }), limit);
    if (!last) return { works: rows };
    const at = p.order?.endsWith("updated") ? last.updated_at : last.created_at;
    return { works: rows, next: { at, id: last.id } };
  }

  /** state.works as the host answers it (StateParams.Query, storage.SelectWorks). */
  #queryWorks(p: StateParams): Work[] {
    if (p.scope_id && !this.#scopes.has(p.scope_id))
      throw unauthorized("scope is not configured for this extension");
    const order = p.order ?? "";
    if (
      !["", "created", "-created", "updated", "-updated"].includes(order) ||
      (p.limit ?? 0) < 0 ||
      (p.states ?? []).some((s) => !workStates.includes(s)) ||
      (p.updated_since !== undefined &&
        Number.isNaN(Date.parse(p.updated_since))) ||
      (p.cursor !== undefined && Number.isNaN(Date.parse(p.cursor.at)))
    )
      throw invalid("malformed works query");
    const limit = Math.min(p.limit ?? 0, MaxWorksPage);
    const byUpdated = order.endsWith("updated");
    const desc = order.startsWith("-");
    // A Work's position: its time as an instant, then its ID.
    const key = (at: string, id: string) => ({ at: Date.parse(at), id });
    const keyOf = (w: Work) =>
      key(byUpdated ? w.updated_at : w.created_at, w.id);
    const cmp = (
      a: { at: number; id: string },
      b: { at: number; id: string },
    ) => (a.at !== b.at ? a.at - b.at : a.id < b.id ? -1 : a.id > b.id ? 1 : 0);
    const since =
      p.updated_since === undefined ? undefined : Date.parse(p.updated_since);
    const cursor =
      p.cursor === undefined ? undefined : key(p.cursor.at, p.cursor.id);
    const selected = this.#works
      .filter(
        (w) =>
          this.#scopes.has(w.scope_id) &&
          (!p.states?.length || p.states.includes(w.state)) &&
          (!p.scope_id || w.scope_id === p.scope_id) &&
          (!p.kind || w.kind === p.kind) &&
          (!p.parent_id || w.parent_id === p.parent_id) &&
          (!p.sources?.length || p.sources.includes(workSource(w))) &&
          (!p.executor || w.latest_executor === p.executor) &&
          (since === undefined || Date.parse(w.updated_at) >= since) &&
          ownsUnder(w, p.key_prefix) &&
          (!p.correlation ||
            (w.correlation_keys ?? []).some(
              (k) =>
                k.source === p.correlation!.source &&
                k.external_id === p.correlation!.external_id,
            )),
      )
      .sort((a, b) =>
        desc ? cmp(keyOf(b), keyOf(a)) : cmp(keyOf(a), keyOf(b)),
      )
      .filter(
        (w) =>
          cursor === undefined ||
          (desc ? cmp(keyOf(w), cursor) < 0 : cmp(keyOf(w), cursor) > 0),
      );
    return limit > 0 ? selected.slice(0, limit) : selected;
  }

  /**
   * The host's write rule (Manifest.CheckWrite): a payload an extension
   * writes is absent, or names the current version of one of its own
   * declared schemas.
   */
  #checkWrite(data: { schema?: string; data?: unknown } | undefined): void {
    const schema = data?.schema ?? "";
    const value = data?.data;
    if (schema === "" && (value === undefined || value === null)) return;
    const name = this.#ext.manifest.name;
    if (!inNamespace(name, schema, "."))
      throw new ProtocolError(
        Code.Schema,
        `schema "${schema}" is outside namespace "${name}"`,
      );
    const m = /^(.+)\.v([1-9][0-9]{0,8})$/.exec(schema);
    const decl =
      m && this.#ext.manifest.provides.schemas?.find((d) => d.name === m[1]);
    const current = decl ? decl.versions[decl.versions.length - 1] : undefined;
    if (!m || current === undefined || Number(m[2]) !== current)
      throw new ProtocolError(
        Code.Schema,
        `schema "${schema}" is not the current version of a schema the extension declares`,
      );
  }

  async #deliver(
    p: IngressDeliverParams,
  ): Promise<{ accepted: AcceptedEvent[]; added: boolean[] }> {
    const src = this.#sources.get(p.name);
    if (src === undefined)
      throw unauthorized("not a source this extension registered");
    const pushed = result(
      PushResult,
      "ingress.push",
      await this.#conn.call("ingress.push", {
        name: p.name,
        source: src.source,
        delivery: {
          ...p.delivery,
          received_at: p.delivery.received_at || this.now(),
        },
      }),
    );
    const out = { accepted: [] as AcceptedEvent[], added: [] as boolean[] };
    const events = [
      ...(pushed.events ?? []),
      ...(pushed.observations ?? []).map((o) => o.event),
    ];
    // Checked before any is accepted, so a refused delivery accepts nothing.
    for (const e of events) this.#checkWrite(e.data);
    for (const e of events) {
      const r = this.#accept(
        src.source.scope_id,
        { ...e, source: e.source || src.source.namespace },
        "",
      );
      out.accepted.push(r.accepted);
      out.added.push(r.added);
    }
    return out;
  }

  #eventAccept(p: EventAcceptParams): unknown {
    if (!p.parent)
      throw unauthorized(
        "a subprocess never mints a causal root outside ingress",
      );
    const e = p.event;
    const name = this.#ext.manifest.name;
    if (!this.#ownFamily(e.type))
      throw new ProtocolError(Code.Undeclared, "family not declared");
    if (!e.source || !inNamespace(name, e.source, "/") || !e.delivery_id)
      throw unauthorized("source is outside the extension's namespace");
    if (e.causation_id || e.execution_id)
      throw unauthorized("causation and execution are assigned by the host");
    this.#checkWrite(e.data);
    this.#checkBatch(p.checks ?? [], p.records ?? [], p.deletes ?? []);
    if (!this.#scopes.has(p.scope_id))
      throw unauthorized("scope is not configured for this extension");
    const parent = this.#causal.get(p.parent);
    if (parent === undefined)
      throw unauthorized("parent is not an accepted event");
    if (parent.scopeId !== p.scope_id)
      throw unauthorized("parent is outside the scope");
    this.#checks(p.checks ?? []);
    const r = this.#accept(
      p.scope_id,
      { ...e, id: `ext/${digest(`${e.source}\x00${e.delivery_id}`)}` },
      p.parent,
    );
    if (r.added) this.#apply(p.records ?? [], p.deletes ?? []);
    return { event: r.accepted, added: r.added };
  }

  /** Records e in scope, deduplicated by ID or delivery, as a root or derived from parent. */
  #accept(
    scopeId: string,
    e: Event,
    parent: string,
  ): { accepted: AcceptedEvent; added: boolean } {
    const id =
      e.id || `ext/${digest(`${e.source ?? ""}\x00${e.delivery_id ?? ""}`)}`;
    for (const x of this.#events) {
      const a = x.accepted.event;
      if (
        a.id === id ||
        (e.delivery_id &&
          a.source === e.source &&
          a.delivery_id === e.delivery_id)
      )
        return { accepted: x.accepted, added: false };
    }
    const received = e.received_at || this.now();
    const event: Event = {
      ...e,
      id,
      received_at: received,
      occurred_at: e.occurred_at || received,
      ...(parent ? { causation_id: parent } : {}),
    };
    const p = parent ? this.#causal.get(parent) : undefined;
    this.#causal.set(id, {
      scopeId,
      root: p?.root ?? id,
      depth: p === undefined ? 0 : p.depth + 1,
    });
    const accepted: AcceptedEvent = {
      event,
      sequence: this.#events.length + 1,
      routed: false,
    };
    this.#events.push({ scopeId, accepted });
    return { accepted, added: true };
  }

  #source(name: string): SourceDecl {
    const s = this.#sources.get(name);
    if (s === undefined)
      throw new Error(
        `sdktest: no source ${name}; configure registered ${[...this.#sources.keys()].join(", ") || "none"}`,
      );
    return s;
  }

  #ownFamily(type: string): boolean {
    return (this.#ext.manifest.provides.families ?? []).some(
      (f) => f.type === type,
    );
  }

  #ownNamespace(ns: string, key: string): void {
    if (!key || !inNamespace(this.#ext.manifest.name, ns, "."))
      throw unauthorized(
        `namespace ${ns} is not owned by ${this.#ext.manifest.name}`,
      );
  }

  #checkBatch(
    checks: {
      namespace: string;
      key: string;
      version?: string;
      absent?: boolean;
    }[],
    puts: { namespace: string; key: string; value: string | null }[],
    deletes: { namespace: string; key: string }[],
  ): void {
    for (const c of checks) {
      this.#ownNamespace(c.namespace, c.key);
      if (Boolean(c.absent) === Boolean(c.version))
        throw invalid("a check names a version or absence");
    }
    for (const p of puts) {
      this.#ownNamespace(p.namespace, p.key);
      if (p.value === null) throw invalid("a put needs a value");
    }
    for (const d of deletes) this.#ownNamespace(d.namespace, d.key);
  }

  #checks(
    checks: {
      namespace: string;
      key: string;
      version?: string;
      absent?: boolean;
    }[],
  ): void {
    for (const c of checks) {
      const v = this.kv(c.namespace, c.key);
      if (v === undefined ? !c.absent : c.absent || kvVersion(v) !== c.version)
        throw new ProtocolError(Code.Conflict, "precondition failed");
    }
  }

  #apply(
    puts: { namespace: string; key: string; value: string | null }[],
    deletes: { namespace: string; key: string }[],
  ): void {
    for (const p of puts) this.#put(p.namespace, p.key, bytes(p.value));
    for (const d of deletes) this.#kv.get(d.namespace)?.delete(d.key);
  }

  #put(ns: string, key: string, value: Uint8Array): void {
    let m = this.#kv.get(ns);
    if (m === undefined) this.#kv.set(ns, (m = new Map()));
    m.set(key, new Uint8Array(value));
  }
}

/** The Work states a query may name (domain.WorkState). */
const workStates = [
  "ready",
  "running",
  "waiting",
  "completed",
  "failed",
  "cancelled",
];

/** About what one kv.list page's entries take up (protocol.MaxKVPageBytes). */
const MaxKVPageBytes = 8 << 20;

/** About what the Events or Work of one page take up (protocol.MaxStatePageBytes). */
const MaxStatePageBytes = 8 << 20;

/**
 * The page that a state read's rows, at most limit of them, fill, always with
 * one at least, and its last when there may be more after it.
 */
function fill<T>(rows: T[], limit: number): { rows: T[]; last?: T } {
  let size = 0;
  for (const [i, row] of rows.entries()) {
    size += Buffer.byteLength(JSON.stringify(row)) + 1;
    if (i > 0 && size > MaxStatePageBytes)
      return { rows: rows.slice(0, i), last: rows[i - 1]! };
  }
  return rows.length < limit ? { rows } : { rows, last: rows[limit - 1]! };
}

/** The most Work one state.works page holds (protocol.MaxWorksPage). */
const MaxWorksPage = 1000;

/** storage.WorkSource: the source of a Work's subject key, or its kind. */
function workSource(w: Work): string {
  return (
    (w.correlation_keys ?? []).find((k) => k.source !== "core.work")?.source ??
    w.kind
  );
}

/** protocol.Namespace (sep ".") and protocol.SourceNamespace (sep "/"). */
function inNamespace(name: string, ns: string, sep: string): boolean {
  return (
    ns === name || (ns.startsWith(name + sep) && ns.length > name.length + 1)
  );
}

// Resource, sandbox and tunnel providers.

/** A site of the test host: runs one command, as a placement's machine would. */
export type TestSite = (cmd: {
  argv: string[];
  dir: string;
  env: string[];
  stdin: Uint8Array;
  timeoutMs: number;
}) =>
  | { exitCode: number; stdout?: Value; stderr?: Value }
  | Promise<{ exitCode: number; stdout?: Value; stderr?: Value }>;

/** The store of a test host's site: runs one command there, for the key it names. */
export type TestStore = (
  cmd: Parameters<TestSite>[0] & { key: string },
) => ReturnType<TestSite>;

function siteGiven(c: SiteCommand): Parameters<TestSite>[0] {
  return {
    argv: [...(c.argv ?? [])],
    dir: c.dir ?? "",
    env: [...(c.env ?? [])],
    stdin: bytes(c.stdin),
    timeoutMs: c.timeout_millis ?? 0,
  };
}

function siteAnswer(out: Awaited<ReturnType<TestSite>>): SiteResult {
  const stdout = toBytes(out.stdout ?? "");
  const stderr = toBytes(out.stderr ?? "");
  return {
    exit_code: out.exitCode,
    ...(stdout.length ? { stdout: base64(stdout) } : {}),
    ...(stderr.length ? { stderr: base64(stderr) } : {}),
  };
}

/** An owner's durable status as a test reports it; unset fields are false. */
export type TestStatusFn = (
  owner: ResourceOwner,
) => Partial<ResourceOwnerStatus> | Promise<Partial<ResourceOwnerStatus>>;

/** What an acquisition answered: the resource, the provider's log, the steps it said it was on, and whether its setup failed. */
export interface TestAcquired {
  resource: Resource;
  log: string;
  steps: string[];
  setupFailed: boolean;
}

/** An instance as a test's host has it on record: id is the host's, given again each time it asks about the same one. */
export interface TestInstance {
  id: string;
  kind: string;
  /** What the provider answered it was called, once it has. */
  ref?: string;
  owner: ResourceOwner;
  config: unknown;
  hostEnv?: Record<string, string>;
}

/**
 * A resource provider type reached over the wire, as the host's adapter
 * reaches a package's: each call one request, a refusal thrown as the
 * ProtocolError it crossed as.
 */
export interface TestResourceProvider {
  acquire(
    owner: ResourceOwner,
    config: unknown,
    request?: {
      mode?: string;
      params?: Payload;
      files?: string[];
      hostEnv?: Record<string, string>;
      /** The site the launch is placed at (TestHostOptions.sites), given only to a type declared with sites. */
      site?: string;
      /** What the acquisition's status answers of another owner; without it, asking is refused. */
      status?: TestStatusFn;
      /** The version to make the resource at, by the provider's naming. */
      version?: string;
      /** The run is signed in only to read. */
      readOnly?: boolean;
    },
  ): Promise<TestAcquired>;
  lookup(owner: ResourceOwner, ref: string): Promise<Resource>;
  /** Asks a provider with refresh for the newest version: of the lease ref, or with none made yet; with look, as the host does while a launch waits, at site when it is placed at one. */
  refresh(
    owner: ResourceOwner,
    config: unknown,
    request?: {
      ref?: string;
      hostEnv?: Record<string, string>;
      look?: boolean;
      site?: string;
    },
  ): Promise<ResourceVersion>;
  /** Asks a provider with read for files at a version, with nothing made, as the host does while a launch waits, at site when it is placed at one. */
  read(
    owner: ResourceOwner,
    config: unknown,
    request: {
      version: string;
      files: string[];
      hostEnv?: Record<string, string>;
      site?: string;
    },
  ): Promise<Record<string, string>>;
  /** Asks a provider with instances to make one, or to find the one made under its id. */
  make(instance: TestInstance): Promise<ProviderMakeResult>;
  /** Asks how a run reaches one, by an access. */
  reach(instance: TestInstance, access: string): Promise<ProviderReachResult>;
  /** Has one removed, whether or not it was ever made. */
  remove(instance: TestInstance): Promise<void>;
  reconcile(status: TestStatusFn): Promise<ResourceReport>;
  sweep(status: TestStatusFn): Promise<ResourceSweepReport>;
  unsaved(): Promise<ResourceUnsaved[]>;
  /** validate resource_mode: the mode the config names, "" for none. */
  modeDefault(config: unknown): Promise<string>;
  /** validate resource_sandbox: throws the refusal, whose detail is the operator's reason. */
  sandboxWorkspace(config: unknown, mode?: string): Promise<void>;
  /** validate resource_site. */
  needsSite(config: unknown): Promise<boolean>;
}

/** The policy of one sandboxed launch a test plans (extension.SandboxPolicy). */
export interface TestSandboxPolicy {
  /** The binding's sandbox config. */
  config: unknown;
  paths?: SandboxPaths;
}

/** A sandbox provider type reached over the wire. */
/** A wrapped launch a test broker answers. */
export interface TestLaunchPlan {
  argv: string[];
  env?: string[];
  signals?: string;
  summary?: string;
  data?: Payload;
  dir?: string;
  replays?: boolean;
}

/** The host's sandbox broker as a test gives it (TestHostOptions.sandbox); throwing a ProtocolError refuses with its code. */
export interface TestSandboxBroker {
  plan(
    needs: SandboxNeeds,
    launch: SandboxLaunch,
    run: string,
  ): TestLaunchPlan | Promise<TestLaunchPlan>;
  adopt(parent: number, run: string): void | Promise<void>;
}

/** The host's container broker as a test gives it (TestHostOptions.container). Without reattach, a reattach is not adoptable. */
export interface TestContainerBroker {
  launch(
    needs: SandboxNeeds,
    launch: SandboxLaunch,
    run: string,
  ): TestLaunchPlan | Promise<TestLaunchPlan>;
  adopt(
    alive: boolean,
    run: string,
  ):
    | { exited?: boolean; exitCode?: number; interrupted?: boolean }
    | Promise<{ exited?: boolean; exitCode?: number; interrupted?: boolean }>;
  /** A new wrapper for the run's pinned container, its output brought back to dir. */
  reattach?(dir: string, run: string): TestLaunchPlan | Promise<TestLaunchPlan>;
}

export interface TestSandboxProvider {
  /** The plan, with the digest the host pins. */
  plan(
    owner: ResourceOwner,
    policy: TestSandboxPolicy,
    needs: SandboxNeeds,
    launch: SandboxLaunch,
  ): Promise<SandboxPlan>;
  adopt(plan: SandboxPlan, parent: number, root: number): Promise<void>;
}

/** One tunnel run the test host holds open. */
export interface TestTunnelRun {
  /** Every URL the run published and the host took, in order ("" while it was down). */
  readonly urls: string[];
  /** The URLs the host refused. */
  readonly refused: string[];
  /** The next published URL not yet read; rejects with a URL the host refused, or if the run ends first. */
  next(): Promise<string>;
  /** Settles when the run's call does: stopped by stop, or ended on its own (error is its refusal). */
  readonly ended: Promise<{ stopped: boolean; error?: unknown }>;
  /** Cancels the run, as the host does when it no longer wants the tunnel. */
  stop(): Promise<void>;
}

/** A tunnel provider type the test host runs. */
export interface TestTunnelProvider {
  start(addr: string, config: unknown): TestTunnelRun;
  /** validate (kind tunnel): throws the refusal. */
  validate(config: unknown): Promise<void>;
}

/** A sandbox plan's digest as the host pins it (extension.SandboxDigest). */
export function sandboxDigest(argv: string[], data: unknown): string {
  return (
    "sha256:" +
    createHash("sha256").update(JSON.stringify({ argv, data })).digest("hex")
  );
}

// Container providers.

/** The policy of one launch a test plans (extension.ContainerPolicy). */
export interface TestContainerPolicy {
  /** The binding's whole container config, provider settings in its provider field. */
  config: unknown;
  paths?: SandboxPaths;
  placement?: string;
}

/** A command a test runs at a placement. */
export interface TestSiteCommand {
  argv: string[];
  dir?: string;
  env?: string[];
  stdin?: Value;
  timeoutMs?: number;
}

function siteCommand(c: TestSiteCommand): SiteCommand {
  const stdin = c.stdin === undefined ? undefined : toBytes(c.stdin);
  return {
    argv: c.argv,
    ...(c.dir ? { dir: c.dir } : {}),
    ...(c.env?.length ? { env: c.env } : {}),
    ...(stdin?.length ? { stdin: base64(stdin) } : {}),
    ...(c.timeoutMs ? { timeout_millis: Math.floor(c.timeoutMs) } : {}),
  };
}

function siteRan(out: SiteResult): TestSiteResult {
  return {
    exitCode: out.exit_code,
    stdout: bytes(out.stdout),
    stderr: bytes(out.stderr),
    truncated: out.truncated === true,
  };
}

/** What a command run at a placement did, as the host reads it. */
export interface TestSiteResult {
  exitCode: number;
  stdout: Uint8Array;
  stderr: Uint8Array;
  truncated: boolean;
}

/**
 * A container provider type reached over the wire, as the host's adapter
 * reaches a package's (extproc's remoteContainer): each call is one
 * container_provider.* request, and a refusal throws the ProtocolError it
 * crossed as. list keeps only what carries the owner's execution label,
 * as the host does.
 */
export interface TestContainerProvider {
  plan(
    owner: ResourceOwner,
    policy: TestContainerPolicy,
    needs: SandboxNeeds,
    launch: SandboxLaunch,
  ): Promise<ContainerPlan>;
  create(
    plan: ContainerPlan,
    labels: Record<string, string>,
  ): Promise<ContainerCreated>;
  signal(ref: ContainerRef, signal: string): Promise<void>;
  stop(ref: ContainerRef, graceMs: number): Promise<void>;
  inspect(ref: ContainerRef): Promise<ContainerState>;
  list(owner: ResourceOwner): Promise<ContainerState[]>;
  remove(ref: ContainerRef): Promise<void>;
  forward(config: unknown): Promise<string>;
  place(
    owner: ResourceOwner,
    config: unknown,
    prefer?: string,
  ): Promise<Placement>;
  siteRun(placement: string, command: TestSiteCommand): Promise<TestSiteResult>;
  /** Runs a command in the store a placement reaches (container_provider.store_run). */
  storeRun(
    placement: string,
    command: { key: string; from: TestSiteCommand; to?: TestSiteCommand },
  ): Promise<{ from: TestSiteResult; to?: TestSiteResult }>;
  collect(ref: ContainerRef): Promise<void>;
  /** Hands the container the forward's material (container_provider.deliver_forward). */
  deliverForward(
    ref: ContainerRef,
    material: {
      host: string;
      port: string;
      ca: string;
      client: string;
      token: string;
    },
  ): Promise<void>;
  reattach(
    ref: ContainerRef,
    at: {
      pin: ContainerPin;
      paths: SandboxPaths;
      tokenFile?: string;
      sameHost?: boolean;
    },
  ): Promise<ContainerCreated>;
}

/** A plan's digest as the host pins it (extension.ContainerDigest). */
export function containerDigest(image: string, data: unknown): string {
  return (
    "sha256:" +
    createHash("sha256").update(JSON.stringify({ image, data })).digest("hex")
  );
}

const containerPayload = (config: unknown) => ({
  schema: "core.config.container.v1",
  data: config ?? {},
});

function hostLabelled(owner: ResourceOwner, s: ContainerState): boolean {
  return (
    owner.execution_id === "" ||
    s.ref.labels?.[ContainerLabel.Execution] === owner.execution_id
  );
}

export {
  type ResourceFixture,
  type ResourceInstanceFixture,
  type SandboxFixture,
  type TunnelFixture,
  checkResourceInstances,
  checkResourceProvider,
  checkSandboxProvider,
  checkTunnelProvider,
} from "./providertest.ts";
export {
  checkContainerForwardDelivery,
  checkContainerForwarder,
  checkContainerPlacer,
  checkContainerProvider,
  type ContainerFixture,
  type ForwardDeliveryFixture,
  type ForwarderFixture,
  type PlacerFixture,
} from "./containertest.ts";
export { ForwardAuthority } from "./forwardca.ts";
export {
  type ActionFixture,
  type PanelFixture,
  type RequestFixture,
  type TestActionProvider,
  checkActions,
  checkPanels,
  checkRequests,
  testScope,
  testWork,
} from "./actiontest.ts";
export {
  type InjectFixture,
  type Persist,
  type StateSweepFixture,
  type TestExecutor,
  type TestRunHandle,
  type TestRunRequestOptions,
  type TestToolCall,
  type TurnFixture,
  TestToolbelt,
  checkExecutor,
  checkInjectExecutor,
  checkStateSweeper,
  checkTurnEnds,
  testRunRequest,
} from "./executortest.ts";
export {
  type ArtifactCase,
  type ArtifactFixture,
  type BackupCase,
  type BackupTargets,
  type TestArtifactProvider,
  type TestArtifactStore,
  type TestArtifactWriter,
  artifactCases,
  backupCases,
  backupPruneCases,
  checkArtifactStore,
  checkBackupDestination,
  testArtifactProvider,
} from "./storetest.ts";
export {
  type TestConfig,
  type TestSetupOptions,
  type TestSetupRecord,
  Redacted,
  configHash,
  redactConfig,
} from "./setuptest.ts";
