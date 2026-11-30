// Executors: executor.* as protocol/sdk serves sdk.Extension.Executors
// (protocol/sdk/sdk.go). An executor is whatever runs an attempt of a
// Work: a shell command, a job queue, a person, a model. The host starts
// an attempt with executor.run, adopts one a restarted process or daemon
// lost with executor.recover, carries a parked one on with
// executor.resume, and observes each through executor.wait on the handle
// the start returned. The attempt saves its continuity state through
// persistRecovery before it is acknowledged, and recover and resume are
// given that state back. The controls (interrupt, inject, stop, forget,
// sweep, live, attach) are served as the spec gives them, and the
// manifest declares exactly those.

import { Code, ConfigError, ProtocolError } from "./errors.ts";
import type { Context } from "./extension.ts";
import type { Host } from "./host.ts";
import { type Infer, type Type, matches, t } from "./schema.ts";
import {
  type ArtifactRef,
  type Event,
  type Execution,
  type ExecutionContext,
  ExecutorKnown,
  ExecutorRunParams,
  ExecutorSweepParams,
  ExecutorTargetParams,
  ExecutorWaitParams,
  type ExecutorDecl,
  type FieldDecl,
  type LiveResult,
  type Payload,
  type Resource,
  ResourceResult,
  type Result,
  type SandboxNeeds,
  type StateSweepReport,
  type Work,
  type WorkspaceRecord,
} from "./wire.ts";

/** How an attempt's process reaches the toolbelt (extension.Toolbelt*). */
export type ToolbeltTransport = "none" | "cli" | "mcp" | "sdk";

/**
 * The mechanical labels a binding's requires is checked against, and a
 * route's binding check sees (domain.Capabilities). interrupt, inject and
 * resume each need their handler. noProcess says the executor runs no
 * process the agent controls, so a scope that requires isolation accepts
 * its bindings without a sandbox or container.
 */
export interface ExecutorCapabilities {
  interrupt?: boolean;
  inject?: boolean;
  resume?: boolean;
  workspace?: boolean;
  toolbelt: ToolbeltTransport;
  noProcess?: boolean;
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
  inputTokens?: number;
  outputTokens?: number;
  cachedTokens?: number;
  cost?: number;
  currency?: string;
  units?: Record<string, number>;
  attribution?: Record<string, string>;
}

/** An attempt's result (extension.Result). */
export interface ExecutorResult {
  outcome: { kind: OutcomeKind; summary?: string; data?: Payload };
  usage?: UsageRecord;
  /** Artifacts the attempt published (host.createArtifact's refs). */
  artifacts?: ArtifactRef[];
  /** A failed outcome that is a retryable limit, with when it resets when known. */
  retry?: { resetAt?: Date | string };
  /** A failed outcome trying again can't cure (the config is wrong). */
  permanent?: boolean;
  /**
   * The injected Events the attempt has evidence it took in (an echo, a
   * read of its inbox), each at most once. Without proof an input stays
   * pending and is presented again.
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
  /** The binding's resource provider, when it declares one. */
  resources?: ResourceBroker;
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
 * throws Code.NotAdoptable when it has nothing to adopt, inject
 * Code.NotAccepting when the Event was definitely not delivered (any
 * other error is ambiguous, and the host retries), live Code.NotLive and
 * attach Code.NothingToAttach.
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
  /** Starts an attempt: persistRecovery first, then launch, then the handle. */
  run(r: AttemptRequest<Infer<S>>, ctx: ExecutorContext): Promise<RunHandle>;
  /**
   * Adopts an attempt from its continuity state, never launching a
   * replacement: its live run, or its finished result. Throws
   * Code.NotAdoptable when the state names nothing it holds.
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
  /** A running attempt's outputs so far; Code.NotLive when none runs here. */
  live?(
    execution: string,
    tail: number,
    ctx: ExecutorContext,
  ): Promise<LiveOut[]>;
  /** The command an operator's takeover of the Work runs; Code.NothingToAttach when there is none yet. */
  attach?(
    work: string,
    ctx: ExecutorContext,
  ): Promise<{ argv: string[]; dir?: string }>;
}

/** @internal An executor's validate and executor.* methods. */
export interface ExecutorHandler {
  decl: ExecutorDecl;
  validate: (config: unknown) => Promise<void>;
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
  if (r.retry !== undefined) {
    out.retry_after = true;
    const at = r.retry.resetAt;
    if (at !== undefined)
      out.retry_reset_at = at instanceof Date ? at.toISOString() : at;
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
  if (r.retry_after)
    out.retry = r.retry_reset_at ? { resetAt: r.retry_reset_at } : {};
  if (r.permanent) out.permanent = true;
  if (r.consumed_inputs?.length) out.consumedInputs = [...r.consumed_inputs];
  if (r.workspace) out.workspace = r.workspace;
  return out;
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

const done = (v: unknown) => v ?? {};

// persist_recovery answers an empty object.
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
  for (const cap of ["sandbox", "container"])
    if ((c as unknown as Record<string, unknown>)[cap])
      throw new Error(
        `sdk: executor ${name}: the TypeScript SDK doesn't serve the ${cap} broker yet`,
      );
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
      ...(c.noProcess ? { no_process: true } : {}),
    },
  };
  const controls = {
    ...(spec.stop ? { stop: true } : {}),
    ...(spec.forget ? { forget: true } : {}),
    ...(spec.sweep ? { sweep: true } : {}),
    ...(spec.attach ? { attach: true } : {}),
    ...(spec.live ? { live: true } : {}),
  };
  if (Object.keys(controls).length > 0) decl.controls = controls;
  if (spec.pool) decl.pool = spec.pool;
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
      ...(req.context.resources ? { resources: broker(ctx.host, run) } : {}),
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

  return {
    decl,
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
        case "executor.live": {
          if (!spec.live) throw unsupported;
          const outs = await spec.live(id, p.tail ?? 0, ctx);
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
      }
      throw new ProtocolError(Code.MethodNotFound, `no such method ${method}`);
    },
  };
}
