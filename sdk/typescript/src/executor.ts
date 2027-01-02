// Executors: executor.* as protocol/sdk serves sdk.Extension.Executors
// (protocol/sdk/sdk.go). An executor is whatever runs an attempt of a
// Work: a shell command, a job queue, a person, a model. The host starts
// an attempt with executor.run, adopts one a restarted process or daemon
// lost with executor.recover, carries a parked one on with
// executor.resume, and observes each through executor.wait on the handle
// the start returned. The attempt saves its continuity state through
// persistRecovery before it is acknowledged, and recover and resume are
// given that state back. The controls (interrupt, inject, stop, forget,
// sweep, live, taken_in, account, attach, container_attach, interactive_launch) are
// served as the spec gives them, and the manifest declares exactly those. A run
// whose binding names a sandbox or container reaches it through the run's
// brokers (sandbox.plan and sandbox.adopt, container.launch, adopt and
// reattach), and the validate kinds executor_mode, executor_playbook,
// executor_probe, executor_needs and executor_folder are answered by the
// hooks given.

import { createHmac } from "node:crypto";
import { Code, ConfigError, ProtocolError } from "./errors.ts";
import type { Context } from "./extension.ts";
import type { Host } from "./host.ts";
import { type Infer, type Type, matches, t } from "./schema.ts";
import {
  type AccountResult,
  type ArtifactRef,
  type Event,
  type Execution,
  type ExecutionContext,
  ContainerAttachParams,
  ContainerExit,
  type ContainerAttachSpec as WireContainerAttachSpec,
  ExecutorAccountParams,
  ExecutorKnown,
  ExecutorRunParams,
  ExecutorSweepParams,
  ExecutorTargetParams,
  ExecutorWaitParams,
  type ExecutorDecl,
  type FieldDecl,
  type LiveResult,
  type Payload,
  InteractiveLaunchParams,
  type InteractiveLaunchSpec as WireInteractiveLaunchSpec,
  type Resource,
  ResourceResult,
  type Result,
  type SandboxLaunch,
  type SandboxNeeds,
  SandboxPlan,
  type ValidateParams,
  type ValidateResult,
  type StateSweepReport,
  type Work,
  type WorkspaceRecord,
} from "./wire.ts";

/** How an attempt's process reaches the toolbelt (extension.Toolbelt*). */
export type ToolbeltTransport = "none" | "cli" | "mcp" | "sdk";

/**
 * The mechanical labels a binding's requires is checked against, and a
 * route's binding check sees (domain.Capabilities). interrupt, inject and
 * resume each need their handler. sandbox and container say the
 * executor runs a binding's launch in its process sandbox or its
 * container, through the run's brokers (AttemptRequest.sandbox and
 * container). noProcess says the executor runs no process the agent
 * controls, so a scope that requires isolation accepts its bindings
 * without a sandbox or container. onDemand says the executor starts a run
 * whose resource isn't made yet (AcquiredResource.unmade), and that when a
 * later attempt or resume has it, the session goes on there: it needs resume,
 * workspace and a toolbelt.
 */
export interface ExecutorCapabilities {
  interrupt?: boolean;
  inject?: boolean;
  resume?: boolean;
  workspace?: boolean;
  toolbelt: ToolbeltTransport;
  sandbox?: boolean;
  container?: boolean;
  noProcess?: boolean;
  onDemand?: boolean;
}

/** The kinds of outcome an attempt can end with (domain.Outcome*). */
export type OutcomeKind = "completed" | "failed" | "waiting" | "handoff";

/**
 * What one segment of an attempt consumed, as the executor counts it
 * (extension.Usage). Budgets are charged in named units: units holds any
 * the executor reports ("usd", "minutes", or its own); the host adds a
 * cost in its currency's code and the tokens itself. What counts as a cost
 * is the executor's to say. attribution describes what did the work
 * ("model", "machine"), for a reader to price it.
 */
export interface UsageRecord {
  /**
   * Every input token of the segment's own model calls, those read from or
   * written to a prompt cache included. Not a conversation's running total.
   */
  inputTokens?: number;
  /** Every output token, reasoning included. */
  outputTokens?: number;
  /** The part of inputTokens read from a cache. */
  cachedTokens?: number;
  cost?: number;
  currency?: string;
  units?: Record<string, number>;
  attribution?: Record<string, string>;
}

/** How much of an account's plan is used, as a provider said on the way (extension.PlanUsage). */
export interface PlanReading {
  /** When the provider said it. A reading without it isn't kept. */
  readAt: Date | string;
  windows: PlanReadingWindow[];
}

/** One limit of a plan (extension.PlanWindow). Leave out what the provider didn't say. */
export interface PlanReadingWindow {
  /** The provider's own name for the limit, unique in the reading. */
  id: string;
  /** What a person calls it ("week"). Leave it out for a limit you don't know, rather than guess. */
  name?: string;
  /** The only use it counts (Account.class), when it is on part of the account's use. */
  class?: string;
  /** Percent used, which may pass 100. */
  usedPercent?: number;
  resetsAt?: Date | string;
  /** How long the window is. */
  lengthSeconds?: number;
}

/** An attempt's result (extension.Result). */
export interface ExecutorResult {
  outcome: { kind: OutcomeKind; summary?: string; data?: Payload };
  usage?: UsageRecord;
  /** Artifacts the attempt published (host.createArtifact's refs). */
  artifacts?: ArtifactRef[];
  /**
   * What the attempt wrote that `artifacts` leaves out and why, in one line
   * for people (the artifact store stayed down). The run's history shows it
   * with the turn's artifacts, so never leave output out without it.
   */
  outputError?: string;
  /**
   * A failed outcome that is a retryable limit, with when it resets. Open
   * Conduit retries shortly after `resetAt`, or after thirty minutes without
   * one. For a passing refusal that names no time, leave `retry` out, so the
   * configured retry delays apply.
   */
  retry?: { resetAt?: Date | string };
  /**
   * A failed outcome because the account the turn signed in with is at its
   * usage limit, with when that resets and the only use (Account.class) it is
   * on, when known. Open Conduit then holds the Work, spending no retry, and
   * other Work on the same account until the limit lifts. It needs `account`;
   * give `retry` too for a host that knows no limits.
   */
  limit?: { resetsAt?: Date | string; class?: string };
  /**
   * A failed outcome because the service the turn's account is with didn't
   * answer: it couldn't be reached, cut the connection off, or said the fault
   * was its own (an HTTP 408 or 5xx). `service` is what a sentence calls it.
   * Open Conduit holds the Work, spending no retry, and tries again, one Work
   * of the account (`account`) at a time, until the service answers or has been
   * away for a day. What the agent's own commands and calls met is never one.
   */
  outage?: { service?: string };
  /**
   * How much of its account's plan the turn was told is used, on any outcome.
   * Open Conduit keeps the latest for each account (`account`) and shows it
   * with its age. Leave it out when the provider said nothing: that is never
   * 0%. What can't be shown is dropped, and never refuses the result.
   */
  plan?: PlanReading;
  /** A failed outcome trying again can't cure (the config is wrong). */
  permanent?: boolean;
  /**
   * The injected Events the attempt has evidence it took in (an echo, a
   * read of its inbox), each at most once. Without proof an input stays
   * pending and is presented again. An attempt that declared a wait or an
   * outcome consumes only what it had taken in by then (takenIn).
   *
   * Name those of the attempt's own inputs too, once the turn was given them
   * and only if the Work's next attempt will still have them (it resumes the
   * conversation). A retry is given the inputs a failed attempt didn't name,
   * so leave them out when you can't tell.
   */
  consumedInputs?: string[];
  /** The resource the attempt ran in, as its provider described it. */
  workspace?: WorkspaceRecord;
}

/** A started attempt the host observes (extension.RunHandle). */
export interface RunHandle {
  /**
   * Resolves with the attempt's result once it ends. The signal aborts
   * when the host stops observing, which doesn't end the attempt: the
   * host may call wait again, on this handle or on a recovered one.
   */
  wait(signal: AbortSignal): Promise<ExecutorResult>;
}

/** What a run asks of its binding's resource provider (extension.ResourceRequest). */
export interface ResourceRequest {
  /** shared, work or fresh; "" for the resource config's default. */
  mode?: string;
  params?: Payload;
  /**
   * Paths within the resource to read (AcquiredResource.files), such as a
   * project's instructions to an agent. A resource on the host may leave them
   * for the run to read itself. With none made yet (AcquiredResource.unmade),
   * a path that ends in / is every file beneath that directory, and acquiring
   * again in the same run reads more and makes nothing.
   */
  files?: string[];
}

/** A resource the run holds (extension.Resource). */
export interface AcquiredResource {
  kind: string;
  ref: string;
  dir: string;
  env: Record<string, string>;
  data: Payload;
  summary: string;
  sandbox?: SandboxNeeds;
  site: string;
  files: Record<string, string>;
  /**
   * The Work had this resource before and it was lost, so what earlier
   * turns left in it is gone: tell an agent that carries on from them.
   */
  remade: boolean;
  /** What the provider says went with it, for the agent to read; may be empty. */
  remadeNote: string;
  /** The version of what the provider provides that this resource holds, by the provider's name for it; empty when it has none. */
  snapshot: string;
  /**
   * The snapshot the Work's last turn started with, when this is another,
   * or empty: tell an agent that carries on from earlier turns both, since
   * what it read then may no longer hold.
   */
  movedFrom: string;
  /**
   * The newest version upstream, by the same naming, or empty when it isn't
   * known. When it differs from snapshot there is something newer than the
   * resource holds: tell the agent, unless latestTold and it carries on from
   * earlier turns.
   */
  latest: string;
  /** The Work's earlier turns were told of latest. */
  latestTold: boolean;
  /**
   * There is no resource: the binding has it made on demand, and the Work has
   * none now. kind, ref and dir are empty, and snapshot is the version the
   * Work is at. Run it as you would one whose binding has no resource; only an
   * executor that declares onDemand is given one.
   */
  unmade: boolean;
  /**
   * The Work's agent asked for the resource (`resource.acquire`) and hasn't
   * been told how that went: it is this one, or with unmade it couldn't be
   * made, and problem says why. Tell it.
   */
  asked: boolean;
  /** Why the resource the agent asked for couldn't be made, for it to read; otherwise empty. */
  problem: string;
  /**
   * With unmade: the files the acquisition named couldn't be read, so files
   * doesn't say which of them there are.
   */
  unread: boolean;
  /** The provider's progress for this acquisition. */
  log: string;
  /** The resource exists, returned for inspection, but its setup failed. */
  setupFailed: boolean;
}

/** The run's resource broker, bound by the host to its trusted owner (extension.ResourceBroker). */
export interface ResourceBroker {
  acquire(r?: ResourceRequest, signal?: AbortSignal): Promise<AcquiredResource>;
  lookup(ref: string, signal?: AbortSignal): Promise<AcquiredResource>;
}

/**
 * A wrapped launch the host planned (extension.SandboxPlan): what the
 * executor runs in place of its own argv, with env, in dir when given.
 * signals says what an interrupt can promise (SandboxSignals). replays,
 * on a container reattach's plan only, says the new wrapper writes the
 * run's whole output from its start, so the executor starts its copy
 * afresh; otherwise it adds what the wrapper writes to the copy it has.
 */
export interface LaunchPlan {
  argv: string[];
  env: string[];
  signals: string;
  summary: string;
  data?: Payload;
  dir: string;
  replays?: boolean;
}

/**
 * The run's process sandbox, bound by the host to the binding's provider
 * and policy (extension.SandboxBroker). Any error means nothing may run.
 */
export interface SandboxBroker {
  /**
   * Wraps one launch; needs are the executor's own, the host merges the rest.
   * Where the wrapper's stdout or stderr is a file, the process gets a pipe
   * that is copied into it, and the file is whole once the wrapper's process
   * group is empty.
   */
  plan(
    needs: SandboxNeeds,
    launch: SandboxLaunch,
    signal?: AbortSignal,
  ): Promise<LaunchPlan>;
  /** Proves a recovered segment's wrapper, pid parent, still runs inside its sandbox; throws when it doesn't. */
  adopt(parent: number, signal?: AbortSignal): Promise<void>;
}

/** How an adopted container's segment ended (extension.ContainerExit). */
export interface ContainerExitStatus {
  exited: boolean;
  exitCode: number;
  interrupted: boolean;
}

/**
 * The run's container, bound by the host to the binding's provider and
 * policy (extension.ContainerBroker). Any error means nothing may run; an
 * adopt or reattach that can't prove the pinned container throws
 * Code.NotAdoptable, or Code.AdoptionUnavailable when its provider couldn't
 * answer.
 */
export interface ContainerBroker {
  /** Creates the launch's container and answers the wrapper's argv and env, with signals term. */
  launch(
    needs: SandboxNeeds,
    launch: SandboxLaunch,
    signal?: AbortSignal,
  ): Promise<LaunchPlan>;
  /**
   * Proves a recovered segment's container is the one pinned: with its
   * wrapper alive, adopted as it runs; with it dead, the exited
   * container's exit.
   */
  adopt(alive: boolean, signal?: AbortSignal): Promise<ContainerExitStatus>;
  /** A new wrapper for a recovered segment's pinned container, its output brought back to run; replays says whether it writes the run's whole output from its start. */
  reattach(run: string, signal?: AbortSignal): Promise<LaunchPlan>;
}

/** An attempt to run, recover or resume (extension.RunRequest). */
export interface AttemptRequest<C = unknown> {
  work: Work;
  execution: Execution;
  /** The selected Event. */
  trigger: Event;
  /** The acceptance-ordered batch, context preceding a wake included. */
  inputs: Event[];
  /** The binding's config data, decoded through the spec's config schema. */
  config: C;
  /** The rest of the execution context as the host sent it: secrets, toolbelt, env, playbooks. */
  context: ExecutionContext;
  /**
   * Durably saves the attempt's continuity state, fenced by the
   * execution's lease: run must call it before it returns the handle, and
   * recover calls it again with the state it was given. It may be called
   * after run returned, to save newer state.
   */
  persistRecovery(state: Payload): Promise<void>;
  /**
   * Says that the service the attempt's account is with has answered this
   * turn, so that Work held because it didn't (a result's `outage`) goes on
   * now rather than when the turn ends. Call it at the first answer. It never
   * rejects, and calling it again changes nothing.
   */
  answered(): Promise<void>;
  /**
   * An Event in the words of the extension that owns its family
   * (event.render_owned), undefined when none has any for it or the host
   * couldn't be asked. An executor that shows Events to an agent asks this
   * before it words one itself, for its inputs and for what is injected later:
   * only the owner knows to say who wrote a message, or how to open its file.
   */
  render(event: Event): Promise<string | undefined>;
  /** The binding's resource provider, when it declares one. */
  resources?: ResourceBroker;
  /** The binding's process sandbox, when it names one (capability sandbox). */
  sandbox?: SandboxBroker;
  /** The binding's container, when it names one (capability container). */
  container?: ContainerBroker;
}

/** A binding as a launch of it for a Work would be given (extension.AccountRequest). */
export interface AccountRequest<C = unknown> {
  work: Work;
  /** The binding's config data, decoded through the spec's config schema. */
  config: C;
  secrets: Record<string, string>;
  hostEnv: Record<string, string>;
  /**
   * The runs are in a container, where the host's own logins aren't, so only
   * what the binding selects signs them in.
   */
  container: boolean;
  /**
   * Makes an account's ID of what tells it from any other: its credential, or
   * the account a login names, and the endpoint it is for. The parts can't be
   * read back from it or checked against a guess, so a credential may be one.
   */
  id(...parts: string[]): string;
}

/** What a binding's runs sign in with (extension.Account). */
export interface Account {
  /** From AccountRequest.id: never a credential, part of one or a plain hash of one. */
  id: string;
  /** What a person would know it by, such as the secret's name. It is shown. */
  name?: string;
  /** What a sentence calls the agent that signs in; the executor's name when absent. */
  agent?: string;
  /** The part of the account's use the runs count towards, where it limits some separately. */
  class?: string;
}

/** What an operator's takeover in the binding's container attaches to (extension.ContainerAttachRequest). */
export interface ContainerAttachRequest<C = unknown> {
  work: Work;
  /** The binding's config data, decoded through the spec's config schema. */
  config: C;
  /** The binding's secrets, as a launch would get them. */
  secrets: Record<string, string>;
  /** The Work's container home. */
  home: string;
}

/** The interactive launch the host's container broker plans for the takeover (extension.ContainerAttachSpec); launch.dir is the workspace. */
export interface ContainerAttachSpec {
  needs: SandboxNeeds;
  launch: SandboxLaunch;
}

/** What an interactive session of the executor's CLI starts on (extension.InteractiveLaunchRequest). */
export interface InteractiveLaunchRequest {
  /** The playbook's text, frontmatter and all. */
  playbook: string;
  /** The playbook's name. */
  name: string;
  summary: string;
  /** Command prefixes the session may run without asking. */
  allow: string[];
  /** The session's working directory. */
  dir: string;
  /** A host directory it may create and write the files its launch needs into. */
  filesDir: string;
  /** The operator's choice of CLI, "" for the executor's default. */
  program: string;
}

/** The command the host execs for an interactive session (extension.InteractiveLaunchSpec). */
export interface InteractiveLaunchSpec {
  argv: string[];
  dir?: string;
  /** The variables to add to the session's environment; never one the host decides. */
  setEnv?: Record<string, string>;
}

/** What an executor's handlers can reach. */
export interface ExecutorContext extends Context {
  /**
   * The executor's state directory, from initialize: the host's
   * executors/<name>, or the extension's own state directory when the host
   * names none. It keeps its runs there.
   */
  stateDir: string;
}

/** Answers which of ids the host holds, asking at most MaxKnownBatch at a time. */
export type KnownFn = (ids: string[]) => Promise<Set<string>>;

/** What a sweep did (extension.StateSweepReport). */
export interface SweepReport {
  /** The executions whose state it released. */
  removed: string[];
  /** State it kept: in_use (a process still runs), unmapped or remove_failed. */
  kept?: { executionId?: string; ref?: string; kept: string }[];
}

/** One output of a running execution so far (extension.LiveOutput). */
export interface LiveOut {
  name: string;
  mediaType: string;
  /** The whole output's length. */
  size: number;
  /** At most its last tail bytes. */
  content: Uint8Array | string;
}

/** The most IDs one known call asks about (extension.MaxKnownBatch). */
export const MaxKnownBatch = 256;

/**
 * An executor (extension.Executor and its optional controls), which a
 * binding names. Errors the host acts on are ProtocolErrors: recover
 * throws Code.NotAdoptable when it has nothing to adopt and
 * Code.AdoptionUnavailable when it can't tell yet, inject
 * Code.NotAccepting when the Event was definitely not delivered (any
 * other error is ambiguous, and the host retries), live Code.NotLive,
 * attach Code.NothingToAttach and continuity.show Code.NoContinuity.
 */
export interface ExecutorSpec<S extends Type<unknown>> {
  capabilities: ExecutorCapabilities;
  /** The binding config's data schema, checked through validate (kind executor) and decoded for each attempt. */
  config?: S;
  /** Further checks of a config the schema accepts; throw ConfigError to refuse. */
  validate?: (config: Infer<S>) => void | Promise<void>;
  /** The binding config's fields, for adapters and the config editor. */
  fields?: FieldDecl[];
  /** "jobs" counts its runs against settings.job_concurrency, not settings.concurrency. */
  pool?: "jobs";
  /**
   * The resource mode a binding config makes it request (shared, work or
   * fresh), "" for the resource config's default; validate kind
   * executor_mode, manifest resource_mode. Config check uses it to tell
   * when a resource config's own mode never applies.
   */
  resourceMode?: (config: Infer<S>) => string;
  /** The playbook a binding config starts its turns on, "" for none; validate kind executor_playbook, manifest playbook. */
  playbook?: (config: Infer<S>) => string;
  /**
   * The command that shows the program a binding config runs is installed
   * where it runs, with the variables it runs with in a container, or
   * undefined for none; validate kind executor_probe, manifest
   * version_probe. A container provider's doctor check runs it in the
   * binding's image, with no network, mounts or secrets.
   */
  versionProbe?: (
    config: Infer<S>,
  ) => { argv: string[]; env?: string[] } | undefined;
  /**
   * What every confined launch of a binding config needs, known without
   * launching: the hosts it reaches and the paths it writes or reads,
   * beneath {workspace} or {run}, or absolute (the Work's home, HOME in a
   * container, is always granted, and a ~ path is ignored), or undefined
   * for none; validate kind executor_needs,
   * manifest launch_needs. Config check refuses a container grant that
   * could never satisfy them. passEnv are the daemon's variables the
   * binding's pass_env names, whose values only a launch has: leave out a
   * need that one of them could change.
   */
  launchNeeds?: (
    config: Infer<S>,
    passEnv: string[],
  ) => SandboxNeeds | undefined;
  /**
   * The files and directories under a Work's container home that hold the
   * executor's session, relative to it (manifest session_paths). The host
   * saves them as each container segment ends and puts them back on a host
   * that lacks them. Name what resuming needs and nothing else: never a
   * credential or a cache.
   */
  sessionPaths?: readonly string[];
  /**
   * Adapts a binding from an included folder's config, before it is
   * validated and stored: resolves relative paths against folder, and may
   * default the folder a binding without a resource runs in; validate
   * kind executor_folder, manifest folder_config. It gets the config as
   * written; throw to refuse it.
   */
  folderConfig?: (
    config: Record<string, unknown>,
    folder: string,
    resource: boolean,
  ) => Record<string, unknown>;
  /** Starts an attempt: persistRecovery first, then launch, then the handle. */
  run(r: AttemptRequest<Infer<S>>, ctx: ExecutorContext): Promise<RunHandle>;
  /**
   * Adopts an attempt from its continuity state, never launching a
   * replacement: its live run, or its finished result. Throws
   * Code.NotAdoptable when the state names nothing it holds, which ends the
   * attempt. Code.AdoptionUnavailable, such as a broker throws, leaves the run
   * going, and the host asks again until the turn's time limit.
   */
  recover(
    r: AttemptRequest<Infer<S>>,
    state: Payload,
    ctx: ExecutorContext,
  ): Promise<RunHandle>;
  /** Carries a parked attempt on with the wake's inputs (capability resume). */
  resume?(
    r: AttemptRequest<Infer<S>>,
    state: Payload,
    ctx: ExecutorContext,
  ): Promise<RunHandle>;
  /** Delivers an accepted Event to the running attempt (capability inject); idempotent per Event ID. */
  inject?(execution: string, event: Event, ctx: ExecutorContext): Promise<void>;
  /** Asks the running attempt to stop (capability interrupt). */
  interrupt?(execution: string, ctx: ExecutorContext): Promise<void>;
  /** Ends whatever of the execution runs at epoch, resolving once nothing of it can; a newer epoch must refuse. */
  stop?(execution: string, epoch: number, ctx: ExecutorContext): Promise<void>;
  /** Releases a terminal execution's private state; idempotent, and never signals a process. */
  forget?(execution: string, ctx: ExecutorContext): Promise<void>;
  /**
   * Releases the state of every execution the host doesn't know, as
   * forget would, and never one whose process still runs; a failing known
   * fails the sweep with nothing more released.
   */
  sweep?(known: KnownFn, ctx: ExecutorContext): Promise<SweepReport>;
  /**
   * Which injected Events (by ID) the running attempt has taken in so far, on
   * the evidence consumedInputs gives (control taken_in). Open Conduit asks as
   * the attempt declares a wait or an outcome. It can act on nothing it takes
   * in later, so whatever the answer leaves out is presented again, as is all
   * injected input of an attempt that declared when this isn't implemented.
   * The attempt is inside its declaring call meanwhile: don't wait for it.
   */
  takenIn?(execution: string, ctx: ExecutorContext): Promise<string[]>;
  /**
   * Which account a binding's runs sign in with (control account), so a
   * result's limit holds only the Work that shares it. Open Conduit asks
   * before a launch and while Work is held. Start nothing and call no model.
   * Throw Code.NoAccount when it can't be told.
   */
  account?(r: AccountRequest<Infer<S>>, ctx: ExecutorContext): Promise<Account>;
  /** A running attempt's outputs so far; Code.NotLive when none runs here. */
  live?(
    execution: string,
    tail: number,
    ctx: ExecutorContext,
  ): Promise<LiveOut[]>;
  /**
   * What the executor keeps for a Work between attempts, such as a
   * conversation (control continuity), for an operator to see or be rid of.
   * show throws Code.NoContinuity when nothing is kept. clear discards it,
   * so the next attempt starts as the first did: clearing nothing succeeds,
   * and it throws Code.Conflict while an attempt of the Work runs here.
   */
  continuity?: {
    show(work: string, tail: number, ctx: ExecutorContext): Promise<LiveOut[]>;
    clear(work: string, ctx: ExecutorContext): Promise<void>;
  };
  /** The command an operator's takeover of the Work runs; Code.NothingToAttach when there is none yet. */
  attach?(
    work: string,
    ctx: ExecutorContext,
  ): Promise<{ argv: string[]; dir?: string }>;
  /**
   * The interactive launch an operator's takeover runs in the binding's
   * container (control container_attach), which the host's container
   * broker plans under the binding's policy.
   */
  containerAttach?(
    r: ContainerAttachRequest<Infer<S>>,
    ctx: ExecutorContext,
  ): Promise<ContainerAttachSpec>;
  /**
   * The command that starts an interactive session of the executor's own
   * CLI on a playbook in the operator's terminal, outside any Work
   * (control interactive_launch). The host decides the playbook, the
   * allowed commands, the directory and the environment; the executor only
   * expresses them in its CLI's terms.
   */
  interactiveLaunch?(
    r: InteractiveLaunchRequest,
    ctx: ExecutorContext,
  ): Promise<InteractiveLaunchSpec>;
  /** Other names an operator may launch it by (`init --with`); they need interactiveLaunch. */
  launchNames?: string[];
}

/** @internal An executor's validate and executor.* methods. */
export interface ExecutorHandler {
  decl: ExecutorDecl;
  validate: (config: unknown) => Promise<void>;
  /** The validate kinds executor_mode, executor_playbook, executor_probe, executor_needs and executor_folder. */
  answer: (p: ValidateParams) => ValidateResult;
  serve: (
    method: string,
    raw: unknown,
    ctx: ExecutorContext,
    runs: ExecutorRuns,
  ) => Promise<unknown>;
}

/** @internal The handles of the attempts a connection started, and the sweeps it serves. */
export class ExecutorRuns {
  readonly #handles = new Map<string, RunHandle>();
  #next = 0;
  readonly #id: () => string;

  constructor(id: () => string) {
    this.#id = id;
  }

  add(h: RunHandle): string {
    const id = `${this.#id()}-${++this.#next}`;
    this.#handles.set(id, h);
    return id;
  }

  get(id: string): RunHandle | undefined {
    return this.#handles.get(id);
  }

  delete(id: string): void {
    this.#handles.delete(id);
  }
}

const reserved = ["attempts", "turns", "active_seconds"];
const unitName = /^[a-z][a-z0-9_.-]{0,31}$/;
const outcomes = new Set(["completed", "failed", "waiting", "handoff"]);

/**
 * Why a result is invalid (extension.ValidateResult), or "" when it is
 * valid: a known outcome kind, a retry or permanent only on a failure and
 * never both, consumed inputs named once each, a cost with a currency, and
 * usage units and attribution of the allowed names, none of them a unit
 * the host counts itself.
 */
export function invalidResult(r: ExecutorResult): string {
  if (!outcomes.has(r?.outcome?.kind)) return "outcome";
  const failed = r.outcome.kind === "failed";
  if (r.retry !== undefined && !failed)
    return "retry hint on a non-failed outcome";
  if (r.permanent && !failed) return "permanent on a non-failed outcome";
  if (r.permanent && r.retry !== undefined)
    return "a permanent failure with a retry hint";
  if (r.limit !== undefined && (!failed || r.permanent))
    return "a usage limit on anything but a failure that can be tried again";
  if (!shown(r.limit?.class ?? "")) return "usage limit class";
  if (
    r.outage !== undefined &&
    (!failed || r.permanent || r.limit !== undefined)
  )
    return "an outage on anything but a failure that can be tried again";
  if (!shown(r.outage?.service ?? "")) return "outage service";
  const seen = new Set<string>();
  for (const id of r.consumedInputs ?? []) {
    if (typeof id !== "string" || id === "" || seen.has(id))
      return "consumed inputs";
    seen.add(id);
  }
  const u = r.usage ?? {};
  for (const n of [u.inputTokens, u.outputTokens, u.cachedTokens])
    if (n !== undefined && !(Number.isInteger(n) && n >= 0))
      return "usage tokens";
  if (
    u.cost !== undefined &&
    (!Number.isFinite(u.cost) || u.cost < 0 || !u.currency)
  )
    return "cost";
  if (reserved.includes((u.currency ?? "").toLowerCase()))
    return "currency names a unit core counts";
  const units = Object.entries(u.units ?? {});
  if (
    units.length > 16 ||
    units.some(
      ([k, v]) =>
        !unitName.test(k) ||
        reserved.includes(k) ||
        !Number.isFinite(v) ||
        v < 0,
    )
  )
    return "usage units";
  const attribution = Object.entries(u.attribution ?? {});
  if (
    attribution.length > 8 ||
    attribution.some(
      ([k, v]) => !unitName.test(k) || typeof v !== "string" || v.length > 256,
    )
  )
    return "usage attribution";
  return "";
}

/** A time as the wire takes it, undefined for one that is no time. */
function wireTime(at: Date | string | undefined): string | undefined {
  if (at === undefined) return undefined;
  const d = new Date(at);
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString();
}

/**
 * A reading as the wire takes it. A figure the host couldn't decode is left
 * out here, so a provider's odd figure costs that figure and never the turn.
 */
function wirePlan(p: PlanReading): Result["plan"] {
  const at = wireTime(p.readAt);
  if (at === undefined) return undefined;
  const windows = (p.windows ?? []).flatMap((w) => {
    if (typeof w.id !== "string") return [];
    const resets = wireTime(w.resetsAt);
    return [
      {
        id: w.id,
        ...(typeof w.name === "string" && w.name ? { name: w.name } : {}),
        ...(typeof w.class === "string" && w.class ? { class: w.class } : {}),
        ...(Number.isFinite(w.usedPercent)
          ? { used_percent: w.usedPercent }
          : {}),
        ...(resets !== undefined ? { resets_at: resets } : {}),
        ...(Number.isSafeInteger(w.lengthSeconds)
          ? { length_seconds: w.lengthSeconds }
          : {}),
      },
    ];
  });
  return { read_at: at, windows };
}

/** The result as executor.wait answers it (protocol.FromResult). */
export function wireResult(r: ExecutorResult): Result {
  const u = r.usage ?? {};
  const usage: Result["usage"] = {};
  if (u.inputTokens !== undefined) usage.input_tokens = u.inputTokens;
  if (u.outputTokens !== undefined) usage.output_tokens = u.outputTokens;
  if (u.cachedTokens !== undefined) usage.cached_tokens = u.cachedTokens;
  if (u.cost !== undefined) usage.cost = u.cost;
  if (u.currency) usage.currency = u.currency;
  if (u.units && Object.keys(u.units).length > 0) usage.units = { ...u.units };
  if (u.attribution && Object.keys(u.attribution).length > 0)
    usage.attribution = { ...u.attribution };
  const out: Result = {
    outcome: {
      kind: r.outcome.kind,
      ...(r.outcome.summary ? { summary: r.outcome.summary } : {}),
      data: r.outcome.data ?? {},
    },
    usage,
  };
  if (r.artifacts?.length) out.artifacts = r.artifacts.map((a) => ({ ...a }));
  if (r.outputError) out.output_error = r.outputError;
  if (r.retry !== undefined) {
    out.retry_after = true;
    const at = r.retry.resetAt;
    if (at !== undefined)
      out.retry_reset_at = at instanceof Date ? at.toISOString() : at;
  }
  if (r.limit !== undefined) {
    const at = r.limit.resetsAt;
    out.limit = {
      ...(at !== undefined
        ? { resets_at: at instanceof Date ? at.toISOString() : at }
        : {}),
      ...(r.limit.class ? { class: r.limit.class } : {}),
    };
  }
  if (r.outage !== undefined)
    out.outage = r.outage.service ? { service: r.outage.service } : {};
  if (r.plan !== undefined) {
    const plan = wirePlan(r.plan);
    if (plan) out.plan = plan;
  }
  if (r.permanent) out.permanent = true;
  if (r.consumedInputs?.length) out.consumed_inputs = [...r.consumedInputs];
  if (r.workspace !== undefined) out.workspace = r.workspace;
  return out;
}

/** The result a wire Result describes (protocol.Result.Extension). */
export function fromWireResult(r: Result): ExecutorResult {
  const u = r.usage ?? {};
  const usage: UsageRecord = {};
  if (u.input_tokens !== undefined) usage.inputTokens = u.input_tokens;
  if (u.output_tokens !== undefined) usage.outputTokens = u.output_tokens;
  if (u.cached_tokens !== undefined) usage.cachedTokens = u.cached_tokens;
  if (u.cost !== undefined) usage.cost = u.cost;
  if (u.currency) usage.currency = u.currency;
  if (u.units) usage.units = { ...u.units };
  if (u.attribution) usage.attribution = { ...u.attribution };
  const out: ExecutorResult = {
    outcome: {
      kind: r.outcome.kind as OutcomeKind,
      ...(r.outcome.summary ? { summary: r.outcome.summary } : {}),
      ...(r.outcome.data?.schema || r.outcome.data?.data !== undefined
        ? { data: r.outcome.data }
        : {}),
    },
    usage,
  };
  if (r.artifacts?.length) out.artifacts = r.artifacts;
  if (r.output_error) out.outputError = r.output_error;
  if (r.retry_after)
    out.retry = r.retry_reset_at ? { resetAt: r.retry_reset_at } : {};
  if (r.limit)
    out.limit = {
      ...(r.limit.resets_at ? { resetsAt: r.limit.resets_at } : {}),
      ...(r.limit.class ? { class: r.limit.class } : {}),
    };
  if (r.outage)
    out.outage = r.outage.service ? { service: r.outage.service } : {};
  if (r.plan)
    out.plan = {
      readAt: r.plan.read_at,
      windows: (r.plan.windows ?? []).map((w) => ({
        id: w.id,
        ...(w.name ? { name: w.name } : {}),
        ...(w.class ? { class: w.class } : {}),
        ...(w.used_percent !== undefined
          ? { usedPercent: w.used_percent }
          : {}),
        ...(w.resets_at ? { resetsAt: w.resets_at } : {}),
        ...(w.length_seconds ? { lengthSeconds: w.length_seconds } : {}),
      })),
    };
  if (r.permanent) out.permanent = true;
  if (r.consumed_inputs?.length) out.consumedInputs = [...r.consumed_inputs];
  if (r.workspace) out.workspace = r.workspace;
  return out;
}

/** An account's ID, as extension.AccountRequest.ID makes it. */
function accountID(key: Uint8Array, parts: string[]): string {
  const mac = createHmac("sha256", key);
  for (const p of parts) {
    const b = Buffer.from(p, "utf8");
    const n = Buffer.alloc(8);
    n.writeBigUInt64BE(BigInt(b.length));
    mac.update(n).update(b);
  }
  return mac.digest("hex").slice(0, 32);
}

/** Whether s is short enough, and printable, to record and show. */
function shown(s: string): boolean {
  return Buffer.byteLength(s) <= 200 && !/[\x00-\x1f\x7f\ufffd]/.test(s);
}

function params<S extends Type<unknown>>(schema: S, raw: unknown): Infer<S> {
  const p = raw ?? {};
  if (!matches(schema, p))
    throw new ProtocolError(Code.Invalid, "malformed params");
  return p;
}

function resource(out: Infer<typeof ResourceResult>): AcquiredResource {
  const r: Resource = out.resource;
  return {
    kind: r.kind,
    ref: r.ref,
    dir: r.dir ?? "",
    env: { ...(r.env ?? {}) },
    data: r.data,
    summary: r.summary ?? "",
    ...(r.sandbox ? { sandbox: r.sandbox } : {}),
    site: r.site ?? "",
    files: { ...(r.files ?? {}) },
    remade: r.remade === true,
    remadeNote: r.remade_note ?? "",
    snapshot: r.snapshot ?? "",
    movedFrom: r.moved_from ?? "",
    latest: r.latest ?? "",
    latestTold: r.latest_told === true,
    unmade: r.unmade === true,
    asked: r.asked === true,
    problem: r.problem ?? "",
    unread: r.unread === true,
    log: out.log ?? "",
    setupFailed: out.setup_failed === true,
  };
}

/** The run's resource broker over resource.acquire and resource.lookup. */
function broker(host: Host, run: string): ResourceBroker {
  return {
    acquire: async (r = {}, signal) =>
      resource(
        await host.call(
          "resource.acquire",
          {
            run_id: run,
            ...(r.mode ? { mode: r.mode } : {}),
            params: r.params ?? {},
            ...(r.files?.length ? { files: r.files } : {}),
          },
          ResourceResult,
          signal,
        ),
      ),
    lookup: async (ref, signal) =>
      resource(
        await host.call(
          "resource.lookup",
          { run_id: run, ref },
          ResourceResult,
          signal,
        ),
      ),
  };
}

function launchPlan(p: Infer<typeof SandboxPlan>): LaunchPlan {
  return {
    argv: [...(p.argv ?? [])],
    env: [...(p.env ?? [])],
    signals: p.signals ?? "",
    summary: p.summary ?? "",
    ...(p.data ? { data: p.data } : {}),
    dir: p.dir ?? "",
    ...(p.replays === true ? { replays: true } : {}),
  };
}

/** The run's sandbox broker over sandbox.plan and sandbox.adopt. */
function sandboxBroker(host: Host, run: string): SandboxBroker {
  return {
    plan: async (needs, launch, signal) =>
      launchPlan(
        await host.call(
          "sandbox.plan",
          { run_id: run, needs, launch },
          SandboxPlan,
          signal,
        ),
      ),
    adopt: async (parent, signal) => {
      await host.call(
        "sandbox.adopt",
        { run_id: run, parent },
        anything,
        signal,
      );
    },
  };
}

/** The run's container broker over container.launch, container.adopt and container.reattach. */
function containerBroker(host: Host, run: string): ContainerBroker {
  return {
    launch: async (needs, launch, signal) =>
      launchPlan(
        await host.call(
          "container.launch",
          { run_id: run, needs, launch },
          SandboxPlan,
          signal,
        ),
      ),
    adopt: async (alive, signal) => {
      const out = await host.call(
        "container.adopt",
        { run_id: run, alive },
        ContainerExit,
        signal,
      );
      return {
        exited: out.exited === true,
        exitCode: out.exit_code ?? 0,
        interrupted: out.interrupted === true,
      };
    },
    reattach: async (r, signal) =>
      launchPlan(
        await host.call(
          "container.reattach",
          { run_id: run, run: r },
          SandboxPlan,
          signal,
        ),
      ),
  };
}

const done = (v: unknown) => v ?? {};

// persist_recovery and answered answer an empty object.
const anything = t.any();

/** The handler of one declared executor, refusing a spec whose capabilities its handlers don't back. */
export function executorHandler<S extends Type<unknown>>(
  name: string,
  spec: ExecutorSpec<S>,
  validateConfig: (
    schema: Type<unknown>,
    config: unknown,
    extra?: (config: never) => void | Promise<void>,
  ) => Promise<void>,
): ExecutorHandler {
  const c = spec.capabilities;
  if (!["none", "cli", "mcp", "sdk"].includes(c?.toolbelt))
    throw new Error(
      `sdk: executor ${name} toolbelt must be none, cli, mcp or sdk`,
    );
  for (const cap of ["interrupt", "inject", "resume"] as const)
    if (c[cap] && spec[cap] === undefined)
      throw new Error(
        `sdk: executor ${name} declares ${cap} but has no ${cap} handler`,
      );
  if (spec.launchNames?.length && spec.interactiveLaunch === undefined)
    throw new Error(
      `sdk: executor ${name} launch names need an interactiveLaunch handler`,
    );
  const launchNames = spec.launchNames ?? [];
  launchNames.forEach((n, i) => {
    // As the manifest rules check it: an identifier, given once, and not
    // the executor's own name.
    if (!/^[a-z][a-z0-9_-]{0,62}$/.test(n))
      throw new Error(`sdk: executor ${name} launch name ${n} is not a name`);
    if (n === name || launchNames.indexOf(n) !== i)
      throw new Error(`sdk: executor ${name} launch name ${n} repeats a name`);
  });
  const schema = spec.config;
  const decode = (p: Payload): Infer<S> => {
    const data = p.data ?? {};
    // A stored binding passed validate; one that no longer matches (a
    // package upgrade changed the schema) runs nothing.
    if (schema !== undefined && !matches(schema, data))
      throw new ProtocolError(
        Code.Invalid,
        "the binding's config doesn't match the executor's",
      );
    return data as Infer<S>;
  };
  const decl: ExecutorDecl = {
    name,
    capabilities: {
      ...(c.interrupt ? { interrupt: true } : {}),
      ...(c.inject ? { inject: true } : {}),
      ...(c.resume ? { resume: true } : {}),
      ...(c.workspace ? { workspace: true } : {}),
      toolbelt: c.toolbelt,
      ...(c.sandbox ? { sandbox: true } : {}),
      ...(c.container ? { container: true } : {}),
      ...(c.noProcess ? { no_process: true } : {}),
      ...(c.onDemand ? { on_demand: true } : {}),
    },
  };
  const controls = {
    ...(spec.stop ? { stop: true } : {}),
    ...(spec.forget ? { forget: true } : {}),
    ...(spec.sweep ? { sweep: true } : {}),
    ...(spec.attach ? { attach: true } : {}),
    ...(spec.containerAttach ? { container_attach: true } : {}),
    ...(spec.live ? { live: true } : {}),
    ...(spec.interactiveLaunch ? { interactive_launch: true } : {}),
    ...(spec.continuity ? { continuity: true } : {}),
    ...(spec.takenIn ? { taken_in: true } : {}),
    ...(spec.account ? { account: true } : {}),
  };
  if (Object.keys(controls).length > 0) decl.controls = controls;
  if (spec.resourceMode) decl.resource_mode = true;
  if (spec.playbook) decl.playbook = true;
  if (spec.versionProbe) decl.version_probe = true;
  if (spec.launchNeeds) decl.launch_needs = true;
  if (spec.sessionPaths?.length) decl.session_paths = [...spec.sessionPaths];
  if (spec.folderConfig) decl.folder_config = true;
  if (spec.pool) decl.pool = spec.pool;
  if (launchNames.length) decl.launch_names = [...launchNames];
  if (spec.fields?.length) decl.fields = spec.fields;

  const start = async (
    method: string,
    raw: unknown,
    ctx: ExecutorContext,
    runs: ExecutorRuns,
  ) => {
    const p = params(ExecutorRunParams, raw);
    const req = p.request;
    const run = p.run_id;
    const r: AttemptRequest<Infer<S>> = {
      work: req.work,
      execution: req.execution,
      trigger: req.trigger,
      inputs: [...(req.inputs ?? [])],
      config: decode(req.context.config),
      context: req.context,
      // Not the request's signal: an attempt may save newer state after
      // run returned, or re-acknowledge it under a new lease.
      persistRecovery: async (state) => {
        await ctx.host.call(
          "execution.persist_recovery",
          { run_id: run, state },
          anything,
        );
      },
      answered: async () => {
        // A host from before the method refuses it, and learns the same from
        // the result.
        await ctx.host
          .call("execution.answered", { run_id: run }, anything)
          .catch(() => undefined);
      },
      render: (event) => ctx.host.renderOwned(event).catch(() => undefined),
      ...(req.context.resources ? { resources: broker(ctx.host, run) } : {}),
      ...(req.context.sandbox && c.sandbox
        ? { sandbox: sandboxBroker(ctx.host, run) }
        : {}),
      ...(req.context.container && c.container
        ? { container: containerBroker(ctx.host, run) }
        : {}),
    };
    let h: RunHandle;
    if (method === "executor.run") h = await spec.run(r, ctx);
    else if (method === "executor.recover") {
      if (p.state === undefined)
        throw new ProtocolError(Code.Invalid, "missing state");
      h = await spec.recover(r, p.state, ctx);
    } else {
      if (spec.resume === undefined || !c.resume || p.state === undefined)
        throw new ProtocolError(Code.Unsupported, "resume");
      h = await spec.resume(r, p.state, ctx);
    }
    if (typeof h?.wait !== "function")
      throw new ProtocolError(Code.Invalid, "no handle");
    return { handle: runs.add(h) };
  };

  // The config a hook reads: the schema's when it matches, else nothing
  // (the host's validate refuses such a config anyway).
  const readable = (config: unknown): Infer<S> | undefined => {
    const data = config ?? {};
    if (schema !== undefined && !matches(schema, data)) return undefined;
    return data as Infer<S>;
  };
  const answer = (p: ValidateParams): ValidateResult => {
    switch (p.kind) {
      case "executor_mode": {
        const config = readable(p.config);
        const mode =
          config === undefined ? "" : (spec.resourceMode?.(config) ?? "");
        return mode ? { mode } : {};
      }
      case "executor_playbook": {
        const config = readable(p.config);
        const playbook =
          config === undefined ? "" : (spec.playbook?.(config) ?? "");
        return playbook ? { playbook } : {};
      }
      case "executor_probe": {
        const config = readable(p.config);
        const probe =
          config === undefined ? undefined : spec.versionProbe?.(config);
        if (!probe?.argv.length) return {};
        return {
          probe: {
            argv: [...probe.argv],
            ...(probe.env?.length ? { env: [...probe.env] } : {}),
          },
        };
      }
      case "executor_needs": {
        const config = readable(p.config);
        const needs =
          config === undefined
            ? undefined
            : spec.launchNeeds?.(config, [...(p.pass_env ?? [])]);
        if (needs === undefined) return {};
        const out: SandboxNeeds = {};
        for (const k of [
          "read",
          "write",
          "read_only",
          "deny",
          "hosts",
          "sockets",
        ] as const) {
          if (needs[k]?.length) out[k] = [...needs[k]];
        }
        return Object.keys(out).length ? { needs: out } : {};
      }
      case "executor_folder": {
        const config = p.config ?? {};
        if (spec.folderConfig === undefined) return { config };
        const bad = new ProtocolError(Code.Invalid, "invalid executor config");
        if (
          typeof config !== "object" ||
          config === null ||
          Array.isArray(config)
        )
          throw bad;
        let out: unknown;
        try {
          out = spec.folderConfig(
            structuredClone(config) as Record<string, unknown>,
            p.folder ?? "",
            p.resource === true,
          );
        } catch {
          throw bad;
        }
        if (typeof out !== "object" || out === null || Array.isArray(out))
          throw bad;
        return { config: out };
      }
    }
    return {};
  };

  return {
    decl,
    answer,
    validate: async (config) => {
      if (schema === undefined) {
        try {
          await spec.validate?.((config ?? {}) as Infer<S>);
        } catch (err) {
          if (err instanceof ConfigError) throw err;
          throw new ProtocolError(Code.Invalid, "invalid executor config");
        }
        return;
      }
      await validateConfig(schema, config, spec.validate as never);
    },
    serve: async (method, raw, ctx, runs) => {
      switch (method) {
        case "executor.run":
        case "executor.recover":
        case "executor.resume":
          return start(method, raw, ctx, runs);
        case "executor.wait": {
          const p = params(ExecutorWaitParams, raw);
          const h = runs.get(p.handle);
          if (h === undefined)
            throw new ProtocolError(Code.NotFound, "unknown handle");
          const result = await h.wait(ctx.signal);
          const invalid = invalidResult(result);
          if (invalid !== "")
            throw new ProtocolError(Code.Invalid, `result: ${invalid}`);
          // Kept until it answers, so a wait the host cancelled can be made again.
          runs.delete(p.handle);
          return wireResult(result);
        }
        case "executor.container_attach": {
          const p = params(ContainerAttachParams, raw);
          if (spec.containerAttach === undefined)
            throw new ProtocolError(Code.Unsupported, method);
          const a = await spec.containerAttach(
            {
              work: p.work,
              config: decode(p.config),
              secrets: { ...(p.secrets ?? {}) },
              home: p.home,
            },
            ctx,
          );
          const out: WireContainerAttachSpec = {
            needs: { ...a.needs },
            launch: { ...a.launch, argv: [...(a.launch.argv ?? [])] },
          };
          return out;
        }
        case "executor.account": {
          const p = params(ExecutorAccountParams, raw);
          if (spec.account === undefined)
            throw new ProtocolError(Code.Unsupported, method);
          const key = Buffer.from(p.key, "base64");
          const a = await spec.account(
            {
              work: p.work,
              config: decode(p.config),
              secrets: { ...(p.secrets ?? {}) },
              hostEnv: { ...(p.host_env ?? {}) },
              container: p.container ?? false,
              id: (...parts) => accountID(key, parts),
            },
            ctx,
          );
          const out: AccountResult = {
            id: a.id,
            ...(a.name ? { name: a.name } : {}),
            ...(a.agent ? { agent: a.agent } : {}),
            ...(a.class ? { class: a.class } : {}),
          };
          return out;
        }
        case "executor.interactive_launch": {
          const p = params(InteractiveLaunchParams, raw);
          if (spec.interactiveLaunch === undefined)
            throw new ProtocolError(Code.Unsupported, method);
          const l = await spec.interactiveLaunch(
            {
              playbook: p.playbook,
              name: p.name,
              summary: p.summary ?? "",
              allow: [...(p.allow ?? [])],
              dir: p.dir ?? "",
              filesDir: p.files_dir,
              program: p.program ?? "",
            },
            ctx,
          );
          const out: WireInteractiveLaunchSpec = {
            argv: [...l.argv],
            ...(l.dir ? { dir: l.dir } : {}),
            ...(l.setEnv && Object.keys(l.setEnv).length > 0
              ? { set_env: { ...l.setEnv } }
              : {}),
          };
          return out;
        }
        case "executor.sweep": {
          const p = params(ExecutorSweepParams, raw);
          if (spec.sweep === undefined)
            throw new ProtocolError(Code.Unsupported, method);
          const known: KnownFn = async (ids) => {
            const out = new Set<string>();
            for (let i = 0; i < ids.length; i += MaxKnownBatch) {
              const batch = ids.slice(i, i + MaxKnownBatch);
              const got = await ctx.host.call(
                "executor.known",
                { sweep: p.sweep, executions: batch },
                ExecutorKnown,
                ctx.signal,
              );
              for (const id of got.known ?? [])
                if (batch.includes(id)) out.add(id);
            }
            return out;
          };
          const rep = await spec.sweep(known, ctx);
          const out: StateSweepReport = {};
          if (rep.removed?.length) out.removed = [...rep.removed];
          if (rep.kept?.length)
            out.kept = rep.kept.map((k) => ({
              ...(k.executionId ? { execution_id: k.executionId } : {}),
              ...(k.ref ? { ref: k.ref } : {}),
              kept: k.kept,
            }));
          return out;
        }
      }
      const p = params(ExecutorTargetParams, raw);
      const id = p.execution_id ?? "";
      const unsupported = new ProtocolError(Code.Unsupported, method);
      switch (method) {
        case "executor.interrupt":
          if (!spec.interrupt || !c.interrupt) throw unsupported;
          return done(await spec.interrupt(id, ctx));
        case "executor.inject":
          if (!spec.inject || !c.inject || p.event === undefined)
            throw unsupported;
          return done(await spec.inject(id, p.event, ctx));
        case "executor.stop":
          if (!spec.stop) throw unsupported;
          return done(await spec.stop(id, p.epoch ?? 0, ctx));
        case "executor.forget":
          if (!spec.forget) throw unsupported;
          return done(await spec.forget(id, ctx));
        case "executor.attach": {
          if (!spec.attach) throw unsupported;
          const a = await spec.attach(p.work_id ?? "", ctx);
          return { argv: [...a.argv], ...(a.dir ? { dir: a.dir } : {}) };
        }
        case "executor.taken_in":
          if (!spec.takenIn) throw unsupported;
          return { events: [...(await spec.takenIn(id, ctx))] };
        case "executor.live": {
          if (!spec.live) throw unsupported;
          return liveResult(await spec.live(id, p.tail ?? 0, ctx));
        }
        case "executor.continuity":
          if (!spec.continuity) throw unsupported;
          return liveResult(
            await spec.continuity.show(p.work_id ?? "", p.tail ?? 0, ctx),
          );
        case "executor.clear_continuity":
          if (!spec.continuity) throw unsupported;
          return done(await spec.continuity.clear(p.work_id ?? "", ctx));
      }
      throw new ProtocolError(Code.MethodNotFound, `no such method ${method}`);
    },
  };
}

function liveResult(outs: LiveOut[]): LiveResult {
  const res: LiveResult = { outputs: [] };
  for (const o of outs) {
    const bytes =
      typeof o.content === "string"
        ? new TextEncoder().encode(o.content)
        : o.content;
    res.outputs.push({
      name: o.name,
      media_type: o.mediaType,
      size: o.size,
      ...(bytes.length > 0
        ? { content: Buffer.from(bytes).toString("base64") }
        : {}),
    });
  }
  return res;
}
