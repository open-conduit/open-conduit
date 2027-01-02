// An executor as the host reaches it over the wire (extproc's
// remoteExecutor), and the conformance checks the Go suite holds an
// executor to: conformance.CheckExecutor, CheckInjectExecutor and
// CheckStateSweeper, for a TypeScript executor reached through the test
// host (TestHost.executor). Each check resolves when the executor keeps the
// contract and rejects with what it broke. checkTurnEnds holds an
// executor that calls the toolbelt to the rule the chat-completions
// executor keeps: a call whose result parks the run ends the turn. The Go
// suites, run against the packaged executor under a real host, are the
// contract; these let a package's own tests hold it there first.

import { mkdtemp, rm } from "node:fs/promises";
import { type IncomingMessage, type Server, createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { Code, ProtocolError } from "./errors.ts";
import {
  type ExecutorResult,
  fromWireResult,
  invalidResult,
} from "./executor.ts";
import { type Infer, type Type, matches } from "./schema.ts";
import {
  type Capabilities,
  type Controls,
  type Event,
  type ExecutionContext,
  ExecutorRunResult,
  type Payload,
  Result,
  LiveResult,
  AccountResult,
  TakenInResult,
  AttachSpec,
  ContainerAttachSpec,
  InteractiveLaunchSpec,
  type RunRequest,
  type SandboxLaunch,
  type SandboxNeeds,
  StateSweepReport,
  ValidateResult,
  type Work,
} from "./wire.ts";

/** What a test attempt is: the IDs, config and context the host would send, the rest defaulted (testRunRequest). */
export interface TestRunRequestOptions {
  executionId?: string;
  workId?: string;
  scopeId?: string;
  /** The binding config's data. */
  config?: unknown;
  configSchema?: string;
  /** The lease epoch (default 1). */
  epoch?: number;
  trigger?: Event;
  inputs?: Event[];
  /** More of the execution context: secrets, toolbelt, env. */
  context?: Partial<ExecutionContext>;
}

/** A RunRequest as the host sends it, with every required field filled in. */
export function testRunRequest(o: TestRunRequestOptions = {}): RunRequest {
  const at = "2026-10-24T12:00:00.000Z";
  const work = o.workId ?? "work";
  const execution = o.executionId ?? "execution";
  return {
    work: {
      id: work,
      kind: "task",
      scope_id: o.scopeId ?? "scope",
      state: "running",
      correlation_keys: null,
      context: {},
      revision: 1,
      created_at: at,
      updated_at: at,
    },
    execution: {
      id: execution,
      work_id: work,
      executor_binding: "binding",
      attempt: 1,
      state: "running",
      trigger_id: o.trigger?.id ?? "trigger",
      lease: { owner: "sdktest", epoch: o.epoch ?? 1, expires_at: at },
      revision: 1,
      created_at: at,
      updated_at: at,
    },
    trigger: o.trigger ?? { id: "trigger", type: "fixture.trigger" },
    ...(o.inputs?.length ? { inputs: o.inputs } : {}),
    context: {
      config: {
        ...(o.configSchema ? { schema: o.configSchema } : {}),
        data: o.config ?? {},
      },
      ...(o.context ?? {}),
    },
  };
}

/** Saves a run's continuity state (the host's execution.persist_recovery); throwing refuses it. */
export type Persist = (state: Payload) => void | Promise<void>;

/** A started attempt, as the host observes it. */
export interface TestRunHandle {
  wait(signal?: AbortSignal): Promise<ExecutorResult>;
}

/**
 * One declared executor as the host reaches it: each call one executor.* request.
 * answered hears of each time the attempt says its account's service answered.
 */
export interface TestExecutor {
  readonly name: string;
  readonly capabilities: Capabilities;
  readonly controls: Controls;
  run(
    r: RunRequest,
    persist?: Persist,
    answered?: () => void,
  ): Promise<TestRunHandle>;
  recover(
    r: RunRequest,
    state: Payload,
    persist?: Persist,
    answered?: () => void,
  ): Promise<TestRunHandle>;
  resume(
    r: RunRequest,
    state: Payload,
    persist?: Persist,
    answered?: () => void,
  ): Promise<TestRunHandle>;
  interrupt(execution: string): Promise<void>;
  inject(execution: string, event: Event): Promise<void>;
  stop(execution: string, epoch: number): Promise<void>;
  forget(execution: string): Promise<void>;
  /** One executor.sweep, its executor.known calls answered by known. */
  sweep(
    known: (ids: string[]) => Iterable<string> | Promise<Iterable<string>>,
  ): Promise<Infer<typeof StateSweepReport>>;
  /** One executor.taken_in. */
  takenIn(execution: string): Promise<string[]>;
  /** One executor.account: the account a binding config signs in with, its ID made with a test key. */
  account(
    work: Work,
    config: unknown,
    o?: {
      secrets?: Record<string, string>;
      hostEnv?: Record<string, string>;
      container?: boolean;
    },
  ): Promise<AccountResult>;
  live(execution: string, tail?: number): Promise<Infer<typeof LiveResult>>;
  /** One executor.continuity: what the executor keeps for a Work. */
  continuity(work: string, tail?: number): Promise<Infer<typeof LiveResult>>;
  /** One executor.clear_continuity. */
  clearContinuity(work: string): Promise<void>;
  attach(work: string): Promise<Infer<typeof AttachSpec>>;
  /** One executor.container_attach for a Work, with the binding's config data. */
  containerAttach(
    work: Work,
    config: unknown,
    o?: { secrets?: Record<string, string>; home?: string },
  ): Promise<{ needs: SandboxNeeds; launch: SandboxLaunch }>;
  /** One executor.interactive_launch; filesDir defaults to "/sdktest/files". */
  interactiveLaunch(r: {
    playbook: string;
    name: string;
    summary?: string;
    allow?: string[];
    dir?: string;
    filesDir?: string;
    program?: string;
  }): Promise<Infer<typeof InteractiveLaunchSpec>>;
  /** The resource mode a binding config requests (validate executor_mode), "" when undeclared or the call fails, as the host reads it. */
  resourceMode(config: unknown): Promise<string>;
  /** The playbook a binding config starts its turns on (validate executor_playbook), "" when undeclared or the call fails. */
  playbook(config: unknown): Promise<string>;
  /** The version probe for a binding config (validate executor_probe), undefined when undeclared, none or the call fails. */
  versionProbe(
    config: unknown,
  ): Promise<{ argv: string[]; env: string[] } | undefined>;
  /** What every confined launch of a binding config needs, given the names in the binding's pass_env (validate executor_needs), undefined when undeclared, none or the call fails. */
  launchNeeds(
    config: unknown,
    passEnv?: string[],
  ): Promise<SandboxNeeds | undefined>;
  /** A binding config adapted to its included folder (validate executor_folder), unchanged when undeclared; a refusal throws, as the host refuses the binding. */
  folderConfig(
    config: unknown,
    folder: string,
    resource: boolean,
  ): Promise<unknown>;
}

/** @internal What the test host keeps for the runs and sweeps it started. */
export interface ExecutorWiring {
  call(method: string, p: unknown, signal?: AbortSignal): Promise<unknown>;
  open(
    run: string,
    persist: Persist | undefined,
    answered: (() => void) | undefined,
    confine: { sandbox: boolean; container: boolean },
  ): { persistErr: () => unknown };
  close(run: string): void;
  sweeps: Map<
    string,
    (ids: string[]) => Iterable<string> | Promise<Iterable<string>>
  >;
  decl:
    | {
        capabilities: Capabilities;
        controls?: Controls;
        resource_mode?: boolean;
        playbook?: boolean;
        version_probe?: boolean;
        launch_needs?: boolean;
        folder_config?: boolean;
      }
    | undefined;
}

function decoded<S extends Type<unknown>>(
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

let runs = 0;

/** @internal */
export function testExecutor(name: string, w: ExecutorWiring): TestExecutor {
  if (w.decl === undefined)
    throw new Error(`sdktest: the extension declares no executor ${name}`);
  const decl = w.decl;
  const start = async (
    method: string,
    r: RunRequest,
    state: Payload | undefined,
    persist: Persist | undefined,
    answered: (() => void) | undefined,
  ): Promise<TestRunHandle> => {
    const run = `sdktest-run-${++runs}`;
    const tracked = w.open(run, persist, answered, {
      sandbox: r.context.sandbox === true,
      container: r.context.container === true,
    });
    let handle: string;
    try {
      const out = decoded(
        ExecutorRunResult,
        method,
        await w.call(method, {
          executor: name,
          run_id: run,
          request: r,
          ...(state === undefined ? {} : { state }),
        }),
      );
      handle = out.handle;
    } catch (err) {
      w.close(run);
      // The extension failed because the host refused persistence: the
      // host's own error, not its echo (as extproc reports it).
      const perr = tracked.persistErr();
      if (perr !== undefined) throw perr;
      throw err;
    }
    return {
      wait: async (signal) => {
        const out = decoded(
          Result,
          "executor.wait",
          await w.call("executor.wait", { executor: name, handle }, signal),
        );
        w.close(run);
        const res = fromWireResult(out);
        const invalid = invalidResult(res);
        if (invalid !== "")
          throw new ProtocolError(Code.Invalid, `result: ${invalid}`);
        return res;
      },
    };
  };
  const target = async (
    method: string,
    declared: boolean | undefined,
    p: Record<string, unknown>,
  ): Promise<unknown> => {
    // Undeclared, it is refused without a call, as extproc refuses it.
    if (!declared) throw new ProtocolError(Code.Unsupported, method);
    return w.call(method, { executor: name, ...p });
  };
  const c = decl.capabilities;
  const x = decl.controls ?? {};
  const validate = async (
    kind: string,
    p: Record<string, unknown>,
  ): Promise<Infer<typeof ValidateResult>> =>
    decoded(
      ValidateResult,
      "validate",
      await w.call("validate", { kind, type: name, ...p }),
    );
  // As the host reads an answer: a failed call is the default.
  const quietly = async <T>(fn: () => Promise<T>, otherwise: T) => {
    try {
      return await fn();
    } catch {
      return otherwise;
    }
  };
  return {
    name,
    capabilities: c,
    controls: x,
    run: (r, persist, answered) =>
      start("executor.run", r, undefined, persist, answered),
    recover: (r, state, persist, answered) =>
      start("executor.recover", r, state, persist, answered),
    resume: async (r, state, persist, answered) => {
      if (!c.resume) throw new ProtocolError(Code.Unsupported, "resume");
      return start("executor.resume", r, state, persist, answered);
    },
    interrupt: async (execution) => {
      await target("executor.interrupt", c.interrupt, {
        execution_id: execution,
      });
    },
    inject: async (execution, event) => {
      await target("executor.inject", c.inject, {
        execution_id: execution,
        event,
      });
    },
    stop: async (execution, epoch) => {
      await target("executor.stop", x.stop, { execution_id: execution, epoch });
    },
    forget: async (execution) => {
      await target("executor.forget", x.forget, { execution_id: execution });
    },
    sweep: async (known) => {
      if (!x.sweep) throw new ProtocolError(Code.Unsupported, "executor.sweep");
      const sweep = `sdktest-sweep-${++runs}`;
      w.sweeps.set(sweep, known);
      try {
        return decoded(
          StateSweepReport,
          "executor.sweep",
          await w.call("executor.sweep", { executor: name, sweep }),
        );
      } finally {
        w.sweeps.delete(sweep);
      }
    },
    takenIn: async (execution) =>
      decoded(
        TakenInResult,
        "executor.taken_in",
        await target("executor.taken_in", x.taken_in, {
          execution_id: execution,
        }),
      ).events,
    live: async (execution, tail = 0) =>
      decoded(
        LiveResult,
        "executor.live",
        await target("executor.live", x.live, {
          execution_id: execution,
          ...(tail > 0 ? { tail } : {}),
        }),
      ),
    continuity: async (work, tail = 0) =>
      decoded(
        LiveResult,
        "executor.continuity",
        await target("executor.continuity", x.continuity, {
          work_id: work,
          ...(tail > 0 ? { tail } : {}),
        }),
      ),
    clearContinuity: async (work) => {
      await target("executor.clear_continuity", x.continuity, {
        work_id: work,
      });
    },
    attach: async (work) =>
      decoded(
        AttachSpec,
        "executor.attach",
        await target("executor.attach", x.attach, { work_id: work }),
      ),
    containerAttach: async (work, config, o = {}) =>
      decoded(
        ContainerAttachSpec,
        "executor.container_attach",
        await target("executor.container_attach", x.container_attach, {
          work,
          config: { data: config ?? {} },
          ...(o.secrets ? { secrets: o.secrets } : {}),
          home: o.home ?? "/sdktest/home",
        }),
      ),
    account: async (work, config, o = {}) =>
      decoded(
        AccountResult,
        "executor.account",
        await target("executor.account", x.account, {
          work,
          config: { data: config ?? {} },
          ...(o.secrets ? { secrets: o.secrets } : {}),
          ...(o.hostEnv ? { host_env: o.hostEnv } : {}),
          ...(o.container ? { container: true } : {}),
          key: Buffer.from("host key").toString("base64"),
        }),
      ),
    interactiveLaunch: async (r) =>
      decoded(
        InteractiveLaunchSpec,
        "executor.interactive_launch",
        await target("executor.interactive_launch", x.interactive_launch, {
          playbook: r.playbook,
          name: r.name,
          ...(r.summary ? { summary: r.summary } : {}),
          ...(r.allow?.length ? { allow: r.allow } : {}),
          ...(r.dir ? { dir: r.dir } : {}),
          files_dir: r.filesDir ?? "/sdktest/files",
          ...(r.program ? { program: r.program } : {}),
        }),
      ),
    resourceMode: async (config) =>
      !decl.resource_mode
        ? ""
        : quietly(
            async () =>
              (await validate("executor_mode", { config: config ?? {} }))
                .mode ?? "",
            "",
          ),
    playbook: async (config) =>
      !decl.playbook
        ? ""
        : quietly(
            async () =>
              (
                (await validate("executor_playbook", { config: config ?? {} }))
                  .playbook ?? ""
              )
                .split(/\s+/)
                .filter(Boolean)
                .join(" "),
            "",
          ),
    versionProbe: async (config) => {
      if (!decl.version_probe) return undefined;
      const probe = await quietly(
        async () =>
          (await validate("executor_probe", { config: config ?? {} })).probe,
        undefined,
      );
      if (!probe?.argv?.length) return undefined;
      return { argv: probe.argv, env: probe.env ?? [] };
    },
    launchNeeds: async (config, passEnv) => {
      if (!decl.launch_needs) return undefined;
      return quietly(
        async () =>
          (
            await validate("executor_needs", {
              config: config ?? {},
              ...(passEnv?.length ? { pass_env: passEnv } : {}),
            })
          ).needs,
        undefined,
      );
    },
    folderConfig: async (config, folder, resource) => {
      if (!decl.folder_config) return config;
      const out = await validate("executor_folder", {
        config: config ?? {},
        folder,
        ...(resource ? { resource } : {}),
      });
      if (out.config === undefined)
        throw new Error(
          "the extension answered no adapted binding config for its folder",
        );
      return out.config;
    },
  };
}

const fail = (message: string): never => {
  throw new Error(message);
};

const same = (a: unknown, b: unknown) =>
  JSON.stringify(a) === JSON.stringify(b);

const toolbelts = new Set(["none", "cli", "mcp", "sdk"]);

function code(err: unknown): string {
  return err instanceof ProtocolError ? err.code : "";
}

/**
 * Checks the attempt lifecycle (conformance.CheckExecutor): run saves its
 * continuity state before it is acknowledged, and its result is valid;
 * recover adopts the attempt from that state without launching a
 * replacement, saving the identical state again under its lease, and
 * keeps the result; recover refuses state it doesn't hold as not
 * adoptable; and a run whose state the host refuses to save fails with
 * that refusal. r must finish on its own.
 */
export async function checkExecutor(
  x: TestExecutor,
  r: RunRequest,
): Promise<void> {
  if (!toolbelts.has(x.capabilities.toolbelt))
    fail(`toolbelt ${x.capabilities.toolbelt} must be none, cli, mcp or sdk`);
  let persisted = false;
  let state: Payload = {};
  const h = await x.run(r, (s) => {
    persisted = true;
    state = s;
  });
  if (!persisted) fail("run acknowledged before recovery metadata");
  const result = await h.wait();
  let reacknowledged = false;
  const adopted = await x.recover(r, state, (p) => {
    if (!same(p, state)) throw new Error("recovery launched replacement");
    reacknowledged = true;
  });
  if (!reacknowledged)
    fail(
      "recovery adopted without re-acknowledging its metadata under the new lease",
    );
  const recovered = await adopted.wait();
  if (!same(result, recovered))
    fail(
      `recovery changed result: ${JSON.stringify(result)} vs ${JSON.stringify(recovered)}`,
    );
  try {
    await x.recover(r, {}, () => {});
    fail("unknown recovery state accepted");
  } catch (err) {
    if (code(err) !== Code.NotAdoptable)
      fail(`unknown recovery state accepted: ${String(err)}`);
  }
  const refused = new Error("persistence failed");
  try {
    const h = await x.run(r, () => {
      throw refused;
    });
    await h.wait();
    fail("recovery persistence failure ignored");
  } catch (err) {
    if (err !== refused)
      fail(`recovery persistence failure ignored: ${String(err)}`);
  }
}

/** An inject-capable executor's running attempt (conformance.InjectFixture). */
export interface InjectFixture {
  executor: TestExecutor;
  /** Starts an attempt that keeps running until finish. */
  request: RunRequest;
  /** Resolves once the running attempt can take input. */
  ready?: () => Promise<void>;
  /** Lets the attempt take in what was injected and finish. */
  finish?: () => Promise<void>;
}

/**
 * Checks the inject acknowledgement (conformance.CheckInjectExecutor):
 * inject to an execution the executor doesn't hold is not accepting; to
 * the running attempt, and again with the same Event, it is accepted; the
 * result proves the attempt took the Event in, exactly once, and may name
 * the request's own inputs beside it; after the result inject is not
 * accepting; and recover gives the same proof.
 */
export async function checkInjectExecutor(f: InjectFixture): Promise<void> {
  const x = f.executor;
  if (!x.capabilities.inject) fail("executor does not advertise inject");
  const r = f.request;
  let state: Payload = {};
  const h = await x.run(r, (s) => {
    state = s;
  });
  await f.ready?.();
  const first: Event = {
    id: "inject-conformance-first",
    type: "fixture.message",
    source: "fixture",
    delivery_id: "first",
    data: { schema: "fixture.message.v1", data: { text: "also this" } },
  };
  const notAccepting = async (what: string, execution: string, e: Event) => {
    try {
      await x.inject(execution, e);
    } catch (err) {
      if (code(err) === Code.NotAccepting) return;
      fail(`inject ${what}: ${String(err)}, want not_accepting`);
    }
    fail(`inject ${what}: accepted, want not_accepting`);
  };
  await notAccepting(
    "to an unknown execution",
    "inject-conformance-unknown",
    first,
  );
  const id = r.execution.id;
  await x
    .inject(id, first)
    .catch((err: unknown) =>
      fail(`inject to the running attempt: ${String(err)}`),
    );
  await x
    .inject(id, first)
    .catch((err: unknown) =>
      fail(`retried inject of the same event: ${String(err)}`),
    );
  await f.finish?.();
  const result = await h.wait();
  const consumed = result.consumedInputs ?? [];
  // It may say it took in what it was started with too.
  const proof = consumed.filter((id) => !r.inputs?.some((e) => e.id === id));
  if (proof.length !== 1 || proof[0] !== first.id)
    fail(
      `consumption proof ${JSON.stringify(consumed)}, want exactly [${first.id}] of what was injected`,
    );
  await notAccepting("after the result", id, {
    id: "inject-conformance-late",
    type: "fixture.message",
    source: "fixture",
    delivery_id: "late",
  });
  const adopted = await x.recover(r, state, (p) => {
    if (!same(p, state)) throw new Error("recovery launched replacement");
  });
  const recovered = await adopted.wait();
  if (!same(recovered.consumedInputs ?? [], consumed))
    fail(
      `recovery changed the consumption proof: ${JSON.stringify(recovered.consumedInputs)} vs ${JSON.stringify(consumed)}`,
    );
}

/** Two attempts of different executions that finish on their own; the sweeps say the host holds known and not unknown (conformance.StateSweepFixture). */
export interface StateSweepFixture {
  executor: TestExecutor;
  known: RunRequest;
  unknown: RunRequest;
}

/**
 * Checks a state sweep (conformance.CheckStateSweeper): a sweep whose
 * known call fails fails, releasing nothing; a sweep asks about the
 * unknown execution, at most MaxKnownBatch at a time, and reports it
 * removed, never the known one; after it the known attempt still recovers
 * with its result and the unknown one is not adoptable; a second sweep
 * removes nothing more.
 */
export async function checkStateSweeper(f: StateSweepFixture): Promise<void> {
  const x = f.executor;
  if (!x.controls.sweep) fail("executor does not sweep its state");
  const known = f.known.execution.id;
  const unknown = f.unknown.execution.id;
  if (known === "" || unknown === "" || known === unknown)
    fail("fixture needs two different executions");
  const finish = async (r: RunRequest) => {
    let state: Payload = {};
    const h = await x.run(r, (s) => {
      state = s;
    });
    return { r, state, result: await h.wait() };
  };
  const k = await finish(f.known);
  const u = await finish(f.unknown);
  const adopt = async (a: typeof k) => {
    const h = await x.recover(a.r, a.state, () => {});
    if (!same(await h.wait(), a.result)) fail("recovery changed the result");
  };
  try {
    await x.sweep(() => {
      throw new Error("known failed");
    });
    fail("a sweep whose known call failed did not fail");
  } catch (err) {
    if (err instanceof Error && err.message.startsWith("a sweep whose"))
      throw err;
  }
  for (const a of [k, u])
    await adopt(a).catch((err: unknown) =>
      fail(
        `a sweep whose known call failed released ${a.r.execution.id}: ${String(err)}`,
      ),
    );
  const asked: string[] = [];
  const oracle = (ids: string[]) => {
    if (ids.length > 256)
      throw new Error(`asked about ${ids.length} executions at once`);
    asked.push(...ids);
    return ids.filter((id) => id === known);
  };
  const report = await x.sweep(oracle);
  if (!asked.includes(unknown)) fail(`the sweep never asked about ${unknown}`);
  if (!(report.removed ?? []).includes(unknown))
    fail(
      `the sweep did not report ${unknown} removed: ${JSON.stringify(report)}`,
    );
  if ((report.removed ?? []).includes(known))
    fail(`the sweep removed ${known}, which the host holds`);
  await adopt(k).catch((err: unknown) =>
    fail(`the known attempt no longer recovers after a sweep: ${String(err)}`),
  );
  try {
    await adopt(u);
    fail(`the unknown attempt's state outlived the sweep`);
  } catch (err) {
    if (code(err) !== Code.NotAdoptable)
      fail(
        `the unknown attempt's state outlived the sweep: recover returned ${String(err)}`,
      );
  }
  const again = await x.sweep(oracle);
  if ((again.removed ?? []).length > 0)
    fail(`a second sweep removed ${JSON.stringify(again.removed)}`);
}

/** One toolbelt call the test toolbelt took. */
export interface TestToolCall {
  operation: string;
  input: unknown;
  requestId: string;
  token: string;
}

/**
 * A toolbelt for executor tests, served on a Unix socket in a directory
 * of its own as the host serves an execution's: POST /v1/toolbelt/call
 * and GET /v1/toolbelt/guidance under its one token. A call to an
 * operation in parks (and the builtin wait) answers with a Wait, as the
 * host answers a call that parks the run; answer overrides any call's
 * result. It records every call it takes.
 */
export class TestToolbelt {
  readonly token = "sdktest-toolbelt-token";
  readonly calls: TestToolCall[] = [];
  readonly parks: Set<string>;
  answer:
    ((c: TestToolCall) => Record<string, unknown> | undefined) | undefined;
  readonly #server: Server;
  readonly #dir: string;
  readonly #socket: string;

  private constructor(server: Server, dir: string, parks: string[]) {
    this.#server = server;
    this.#dir = dir;
    this.#socket = join(dir, "toolbelt.sock");
    this.parks = new Set(parks);
  }

  /** Starts one, parking the run on calls to parks. Close it when the test ends. */
  static async start(parks: string[] = []): Promise<TestToolbelt> {
    const dir = await mkdtemp(join(tmpdir(), "sdktest-toolbelt-"));
    let belt: TestToolbelt | undefined;
    const server = createServer((req, res) => {
      void belt!.#serve(req).then(
        ([status, body]) => {
          res.writeHead(status, { "Content-Type": "application/json" });
          res.end(JSON.stringify(body));
        },
        () => {
          res.writeHead(500);
          res.end();
        },
      );
    });
    belt = new TestToolbelt(server, dir, parks);
    await new Promise<void>((resolve, reject) => {
      server.once("error", reject);
      server.listen(join(dir, "toolbelt.sock"), resolve);
    });
    return belt;
  }

  /** The endpoint an execution context names it by. */
  get endpoint(): string {
    return `unix://${this.#socket}`;
  }

  /** The execution context's toolbelt fields. */
  get context(): Partial<ExecutionContext> {
    return { toolbelt_endpoint: this.endpoint, toolbelt_token: this.token };
  }

  async close(): Promise<void> {
    await new Promise<void>((resolve) => this.#server.close(() => resolve()));
    await rm(this.#dir, { recursive: true, force: true });
  }

  async #serve(req: IncomingMessage): Promise<[number, unknown]> {
    const chunks: Buffer[] = [];
    for await (const c of req) chunks.push(c as Buffer);
    const auth = req.headers.authorization ?? "";
    const token = auth.startsWith("Bearer ") ? auth.slice(7) : "";
    if (token !== this.token)
      return [401, { error: { code: "unauthorized", message: "bad token" } }];
    if (req.method === "GET" && req.url === "/v1/toolbelt/guidance")
      return [200, { data: { guidance: [], operations: [], granted: [] } }];
    if (req.method !== "POST" || req.url !== "/v1/toolbelt/call")
      return [404, { error: { code: "not_found", message: "no such path" } }];
    let body: { operation?: unknown; input?: unknown; request_id?: unknown };
    try {
      body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
    } catch {
      return [400, { error: { code: "bad_request", message: "not JSON" } }];
    }
    if (typeof body.operation !== "string" || body.operation === "")
      return [400, { error: { code: "bad_request", message: "no operation" } }];
    const c: TestToolCall = {
      operation: body.operation,
      input: body.input,
      requestId: typeof body.request_id === "string" ? body.request_id : "",
      token,
    };
    this.calls.push(c);
    const given = this.answer?.(c);
    if (given !== undefined) return [200, { data: given }];
    const n = this.calls.length;
    const wait = {
      id: `wait/${n}`,
      work_id: "work",
      state: "active",
      description: `parked by ${c.operation}`,
    };
    if (c.operation === "wait") return [200, { data: { wait } }];
    if (c.operation === "declare_outcome") return [200, { data: {} }];
    if (c.operation === "read_context")
      return [200, { data: { context: { schema: "", data: {} } } }];
    const output = { schema: `${c.operation}.v1`, data: {} };
    if (this.parks.has(c.operation)) return [200, { data: { output, wait } }];
    return [200, { data: { output } }];
  }
}

/** An attempt that calls the toolbelt, and the toolbelt it calls (checkTurnEnds). */
export interface TurnFixture {
  executor: TestExecutor;
  /** An attempt whose context names belt, that calls operation park and then goes on calling. */
  request: RunRequest;
  belt: TestToolbelt;
  /** The operation whose result parks the run; belt must park on it. */
  park: string;
}

/**
 * Checks that a call whose result parks the run ends the turn, whichever
 * operation made it: the attempt makes no toolbelt call after it, and
 * ends with a waiting or handoff outcome rather than going on to complete
 * or fail.
 */
export async function checkTurnEnds(f: TurnFixture): Promise<void> {
  if (!f.belt.parks.has(f.park)) fail(`the toolbelt doesn't park on ${f.park}`);
  const before = f.belt.calls.length;
  const h = await f.executor.run(f.request, () => {});
  const result = await h.wait();
  const calls = f.belt.calls.slice(before).map((c) => c.operation);
  const at = calls.indexOf(f.park);
  if (at < 0)
    fail(`the attempt never called ${f.park}: ${JSON.stringify(calls)}`);
  if (at !== calls.length - 1)
    fail(
      `the attempt went on calling after ${f.park} parked the run: ${JSON.stringify(calls.slice(at + 1))}`,
    );
  if (result.outcome.kind !== "waiting" && result.outcome.kind !== "handoff")
    fail(
      `the parked attempt ended ${result.outcome.kind}, want waiting or handoff`,
    );
}
