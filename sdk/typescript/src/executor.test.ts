// The executor surface: a reference executor, a shell-style one that keeps
// its attempts in memory, passes the conformance checks through the test
// host, and weakened ones each fail the check that covers what they break.

import assert from "node:assert/strict";
import { chmod, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, describe, it } from "node:test";
import {
  Code,
  ProtocolError,
  type ExecutorResult,
  type RunHandle,
  type SweepReport,
  Toolbelt,
  ToolbeltError,
  TurnEnded,
  extension,
  fromWireResult,
  invalidResult,
  t,
  toolbelt,
  wireResult,
} from "./index.ts";
import {
  TestToolbelt,
  checkExecutor,
  checkInjectExecutor,
  checkStateSweeper,
  checkTurnEnds,
  testHost,
  testRunRequest,
} from "./testing.ts";
import type { Event, Payload } from "./wire.ts";

type Weakness =
  | "replaces"
  | "forgets_inputs"
  | "sweeps_known"
  | "keeps_calling"
  | "ignores_persist";

interface Attempt {
  epoch: number;
  inbox: Event[];
  result?: ExecutorResult;
  finish: () => void;
  done: Promise<ExecutorResult>;
}

/**
 * The reference executor: each attempt is a job with an inbox, finishing at
 * once with {"auto": true} or when the test finishes it, after making the
 * toolbelt calls its config names in order. A call whose result parks the
 * run ends the attempt waiting on it. Its result says it took in what it was
 * injected, and whatever its config names.
 */
function reference(weak?: Weakness) {
  const attempts = new Map<string, Attempt>();
  const config = t.object({
    auto: t.optional(t.boolean()),
    calls: t.optional(t.array(t.string())),
    names: t.optional(t.array(t.string())),
  });
  const handle = (a: Attempt): RunHandle => ({
    wait: (signal) =>
      new Promise((resolve, reject) => {
        signal.addEventListener("abort", () => reject(signal.reason), {
          once: true,
        });
        a.done.then(resolve, reject);
      }),
  });
  const state = (execution: string): Payload => ({
    schema: "ref.run.v1",
    data: { execution },
  });
  const ext = extension("ref", { version: "0.1.0" }).executor("ref", {
    capabilities: { inject: true, interrupt: true, toolbelt: "sdk" },
    config,
    validate: (c) => {
      if (c.auto && c.calls?.length) throw new Error("auto makes no calls");
    },
    fields: [{ name: "auto", help: "Finish at once." }],
    run: async (r) => {
      const id = r.execution.id;
      if (weak !== "ignores_persist") await r.persistRecovery(state(id));
      let finish!: () => void;
      const finished = new Promise<void>((resolve) => (finish = resolve));
      const a: Attempt = {
        epoch: r.execution.lease.epoch,
        inbox: [],
        finish,
        done: undefined as never,
      };
      a.done = (async (): Promise<ExecutorResult> => {
        if (!r.config.auto) await finished;
        let parked: ExecutorResult | undefined;
        const once = toolbelt(r.context);
        for (const op of r.config.calls ?? []) {
          // keeps_calling makes each call on a fresh toolbelt, so none
          // of them knows the turn ended.
          const belt = weak === "keeps_calling" ? toolbelt(r.context)! : once!;
          try {
            await belt.operation(op, {});
          } catch (err) {
            if (err instanceof TurnEnded) break;
            throw err;
          }
          if (belt.ended && parked === undefined)
            parked = {
              outcome: { kind: "waiting", summary: belt.ended.summary },
            };
        }
        const seen = [
          ...new Set([...(r.config.names ?? []), ...a.inbox.map((e) => e.id!)]),
        ];
        const consumed = weak === "forgets_inputs" ? [] : seen;
        a.result = parked ?? {
          outcome: { kind: "completed", summary: "finished" },
          usage: { units: { steps: 1 }, attribution: { runner: "ref" } },
          ...(consumed.length ? { consumedInputs: consumed } : {}),
        };
        return a.result;
      })();
      attempts.set(id, a);
      return handle(a);
    },
    recover: async (r, s) => {
      const id = r.execution.id;
      const a = attempts.get(id);
      const data = s.data as { execution?: string } | undefined;
      if (s.schema !== "ref.run.v1" || data?.execution !== id || !a)
        throw new ProtocolError(Code.NotAdoptable, "nothing to adopt");
      await r.persistRecovery(weak === "replaces" ? state(`${id}-new`) : s);
      return handle(a);
    },
    inject: async (execution, event) => {
      const a = attempts.get(execution);
      if (a === undefined || a.result !== undefined)
        throw new ProtocolError(Code.NotAccepting, "not running here");
      a.inbox.push(event);
    },
    interrupt: async (execution) => {
      const a = attempts.get(execution);
      if (a === undefined || a.result !== undefined)
        throw new ProtocolError(Code.NotAccepting, "not running here");
      a.finish();
    },
    forget: async (execution) => {
      attempts.delete(execution);
    },
    sweep: async (known): Promise<SweepReport> => {
      const held = await known([...attempts.keys()]);
      const removed: string[] = [];
      for (const [id, a] of attempts) {
        if (held.has(id) && weak !== "sweeps_known") continue;
        if (a.result === undefined) continue;
        attempts.delete(id);
        removed.push(id);
      }
      return { removed };
    },
  });
  return {
    ext,
    finish: (id: string) => attempts.get(id)?.finish(),
    running: (id: string) => attempts.has(id),
  };
}

const auto = (id: string, more: Parameters<typeof testRunRequest>[0] = {}) =>
  testRunRequest({ executionId: id, config: { auto: true }, ...more });

describe("executor", () => {
  it("declares its capabilities and the controls its handlers give", () => {
    const { ext } = reference();
    assert.deepEqual(ext.manifest.provides.executors, [
      {
        name: "ref",
        capabilities: { interrupt: true, inject: true, toolbelt: "sdk" },
        controls: { forget: true, sweep: true },
        fields: [{ name: "auto", help: "Finish at once." }],
      },
    ]);
  });

  it("declares no_process, the pool and nothing it doesn't serve", () => {
    const ext = extension("person", { version: "0.1.0" }).executor("person", {
      capabilities: { toolbelt: "none", noProcess: true },
      pool: "jobs",
      run: async () => ({
        wait: async () => ({ outcome: { kind: "handoff" } }),
      }),
      recover: async () => {
        throw new ProtocolError(Code.NotAdoptable);
      },
    });
    assert.deepEqual(ext.manifest.provides.executors, [
      {
        name: "person",
        capabilities: { toolbelt: "none", no_process: true },
        pool: "jobs",
      },
    ]);
  });

  it("refuses a capability with no handler behind it", () => {
    const spec = {
      run: async () => ({
        wait: async () => ({ outcome: { kind: "completed" as const } }),
      }),
      recover: async () => ({
        wait: async () => ({ outcome: { kind: "completed" as const } }),
      }),
    };
    for (const cap of ["inject", "interrupt", "resume"])
      assert.throws(
        () =>
          extension("x", { version: "0" }).executor("x", {
            ...spec,
            capabilities: { toolbelt: "none", [cap]: true },
          }),
        new RegExp(`declares ${cap}`),
      );
    assert.throws(
      () =>
        extension("x", { version: "0" }).executor("x", {
          ...spec,
          capabilities: { toolbelt: "shell" as never },
        }),
      /toolbelt must be/,
    );
  });

  it("checks a binding's config through validate", async () => {
    const h = await testHost(reference().ext);
    after(() => h.close());
    await h.validate("executor", "ref", { auto: true });
    await assert.rejects(h.validate("executor", "ref", { auto: "yes" }), {
      code: Code.Invalid,
    });
    await assert.rejects(
      h.validate("executor", "ref", { auto: true, calls: ["x.y"] }),
      { code: Code.Invalid },
    );
  });

  it("passes the lifecycle, inject and sweep checks", async () => {
    const ref = reference();
    const h = await testHost(ref.ext);
    after(() => h.close());
    const x = h.executor("ref");
    await checkExecutor(x, auto("execution"));
    const req = testRunRequest({ executionId: "inject-execution" });
    await checkInjectExecutor({
      executor: x,
      request: req,
      finish: async () => ref.finish("inject-execution"),
    });
    await checkStateSweeper({
      executor: x,
      known: auto("known"),
      unknown: auto("unknown"),
    });
  });

  it("lets an attempt say it took in its own inputs, and no others", async () => {
    const check = async (names: string[]) => {
      const ref = reference();
      const h = await testHost(ref.ext);
      after(() => h.close());
      await checkInjectExecutor({
        executor: h.executor("ref"),
        request: testRunRequest({
          executionId: "inject-execution",
          config: { names },
          inputs: [{ id: "asked", type: "fixture.message", source: "fixture" }],
        }),
        finish: async () => ref.finish("inject-execution"),
      });
    };
    await check(["asked"]);
    await assert.rejects(check(["never-given"]), /consumption proof/);
  });

  it("shows and clears what it keeps for a Work", async () => {
    const kept = new Map([["work-1", "hello world"]]);
    const ext = extension("ref", { version: "0.1.0" });
    ext.executor("ref", {
      capabilities: { toolbelt: "none" },
      config: t.object({}),
      run: async () => {
        throw new ProtocolError(Code.Unsupported);
      },
      recover: async () => {
        throw new ProtocolError(Code.NotAdoptable);
      },
      continuity: {
        show: async (work, tail) => {
          const text = kept.get(work);
          if (text === undefined) throw new ProtocolError(Code.NoContinuity);
          return [
            {
              name: "conversation",
              mediaType: "text/plain",
              size: text.length,
              content: tail > 0 ? text.slice(-tail) : text,
            },
          ];
        },
        clear: async (work) => {
          kept.delete(work);
        },
      },
    });
    const h = await testHost(ext);
    after(() => h.close());
    const x = h.executor("ref");
    const [out] = (await x.continuity("work-1", 5)).outputs;
    assert.equal(out?.size, 11);
    assert.equal(Buffer.from(out?.content ?? "", "base64").toString(), "world");
    await x.clearContinuity("work-1");
    await assert.rejects(x.continuity("work-1"), { code: Code.NoContinuity });
  });

  it("answers what a running attempt has taken in", async () => {
    const ext = extension("ref", { version: "0.1.0" });
    ext.executor("ref", {
      capabilities: { toolbelt: "none" },
      config: t.object({}),
      run: async () => {
        throw new ProtocolError(Code.Unsupported);
      },
      recover: async () => {
        throw new ProtocolError(Code.NotAdoptable);
      },
      takenIn: async (execution) => (execution === "e" ? ["ev-1"] : []),
    });
    const h = await testHost(ext);
    after(() => h.close());
    const x = h.executor("ref");
    assert.deepEqual(await x.takenIn("e"), ["ev-1"]);
    assert.deepEqual(await x.takenIn("unknown"), []);
  });

  it("answers the account a binding signs in with", async () => {
    const ext = extension("ref", { version: "0.1.0" });
    ext.executor("ref", {
      capabilities: { toolbelt: "none" },
      config: t.object({ region: t.optional(t.string()) }),
      run: async () => {
        throw new ProtocolError(Code.Unsupported);
      },
      recover: async () => {
        throw new ProtocolError(Code.NotAdoptable);
      },
      account: async (r) => {
        const key = r.secrets.KEY;
        if (key === undefined) throw new ProtocolError(Code.NoAccount);
        return { id: r.id(key, r.config.region ?? ""), name: "KEY" };
      },
    });
    const h = await testHost(ext);
    after(() => h.close());
    const x = h.executor("ref");
    const work = testRunRequest().work;
    // The ID extension.AccountRequest.ID gives the same parts and key, so an
    // executor may move between the SDKs with its Work held (#1404).
    assert.deepEqual(
      await x.account(work, { region: "eu" }, { secrets: { KEY: "sk-value" } }),
      { id: "d4794f84533a2c746f29bb9bfe00c9be", name: "KEY" },
    );
    await assert.rejects(x.account(work, {}), { code: Code.NoAccount });
  });

  it("carries how much of a plan is used, less what the host couldn't read", () => {
    const at = "2026-12-25T13:29:08.097Z";
    const week = {
      id: "seven_day",
      name: "week",
      usedPercent: 62,
      resetsAt: "2026-12-26T09:00:00.000Z",
      lengthSeconds: 604800,
    };
    const plan = { readAt: new Date(at), windows: [week] };
    const told: ExecutorResult = { outcome: { kind: "completed" }, plan };
    assert.equal(invalidResult(told), "");
    const wire = wireResult(told);
    assert.deepEqual(wire.plan, {
      read_at: at,
      windows: [
        {
          id: "seven_day",
          name: "week",
          used_percent: 62,
          resets_at: "2026-12-26T09:00:00.000Z",
          length_seconds: 604800,
        },
      ],
    });
    assert.deepEqual(fromWireResult(wire).plan, {
      readAt: at,
      windows: [week],
    });
    const odd = wireResult({
      ...told,
      plan: {
        readAt: at,
        windows: [
          { id: "w", usedPercent: NaN, resetsAt: "soon", lengthSeconds: 1.5 },
        ],
      },
    });
    assert.deepEqual(odd.plan, { read_at: at, windows: [{ id: "w" }] });
    assert.equal(
      wireResult({ ...told, plan: { readAt: "once", windows: [week] } }).plan,
      undefined,
    );
  });

  it("carries a usage limit on a failure only", () => {
    const at = "2026-12-25T05:46:00.000Z";
    const limited: ExecutorResult = {
      outcome: { kind: "failed" },
      limit: { resetsAt: new Date(at), class: "opus" },
    };
    assert.equal(invalidResult(limited), "");
    const wire = wireResult(limited);
    assert.deepEqual(wire.limit, { resets_at: at, class: "opus" });
    assert.deepEqual(fromWireResult(wire).limit, {
      resetsAt: at,
      class: "opus",
    });
    assert.notEqual(invalidResult({ ...limited, permanent: true }), "");
    assert.notEqual(
      invalidResult({ ...limited, outcome: { kind: "completed" } }),
      "",
    );
    assert.notEqual(
      invalidResult({ ...limited, limit: { class: "a\nb" } }),
      "",
    );
  });

  it("carries an outage on a failure only", () => {
    const away: ExecutorResult = {
      outcome: { kind: "failed" },
      outage: { service: "Anthropic" },
    };
    assert.equal(invalidResult(away), "");
    const wire = wireResult(away);
    assert.deepEqual(wire.outage, { service: "Anthropic" });
    assert.deepEqual(fromWireResult(wire).outage, { service: "Anthropic" });
    const unnamed = wireResult({ ...away, outage: {} });
    assert.deepEqual(unnamed.outage, {});
    assert.deepEqual(fromWireResult(unnamed).outage, {});
    for (const bad of [
      { permanent: true },
      { limit: {} },
      { outcome: { kind: "completed" as const } },
      { outage: { service: "a\nb" } },
    ])
      assert.notEqual(invalidResult({ ...away, ...bad }), "");
  });

  it("tells the host its account's service answered", async () => {
    const ext = extension("acme", { version: "0" }).executor("acme", {
      capabilities: { toolbelt: "none" },
      run: async (r) => {
        await r.persistRecovery({ schema: "acme.v1", data: {} });
        await r.answered();
        return { wait: async () => ({ outcome: { kind: "completed" } }) };
      },
      recover: async () => {
        throw new ProtocolError(Code.NotAdoptable);
      },
    });
    const h = await testHost(ext);
    after(() => h.close());
    let answers = 0;
    const x = h.executor("acme");
    const run = await x.run(
      auto("e"),
      () => {},
      () => answers++,
    );
    assert.equal(answers, 1);
    assert.equal((await run.wait()).outcome.kind, "completed");
    // A host that refuses the call costs the turn nothing.
    const refused = await x.run(
      auto("e2"),
      () => {},
      () => {
        throw new ProtocolError(Code.MethodNotFound, "execution.answered");
      },
    );
    assert.equal((await refused.wait()).outcome.kind, "completed");
  });

  it("gives a run its events in their owner's words", async () => {
    const told: (string | undefined)[] = [];
    const ext = extension("acme", { version: "0" }).executor("acme", {
      capabilities: { toolbelt: "none" },
      run: async (r) => {
        await r.persistRecovery({ schema: "acme.v1", data: {} });
        for (const type of ["slack.message", "nobody.owns", "host.down"])
          told.push(await r.render({ ...r.trigger, type }));
        return { wait: async () => ({ outcome: { kind: "completed" } }) };
      },
      recover: async () => {
        throw new ProtocolError(Code.NotAdoptable);
      },
    });
    const h = await testHost(ext, {
      renderOwned: (e) => {
        if (e.type === "host.down") throw new ProtocolError(Code.Internal);
        return e.type === "slack.message" ? "### From sam" : undefined;
      },
    });
    after(() => h.close());
    await h.executor("acme").run(auto("e"), () => {});
    assert.deepEqual(told, ["### From sam", undefined, undefined]);
  });

  it("refuses a control the manifest doesn't declare without calling", async () => {
    const h = await testHost(reference().ext);
    after(() => h.close());
    const x = h.executor("ref");
    await assert.rejects(x.stop("e", 1), { code: Code.Unsupported });
    await assert.rejects(x.live("e"), { code: Code.Unsupported });
    await assert.rejects(x.takenIn("e"), { code: Code.Unsupported });
    await assert.rejects(x.account(testRunRequest().work, {}), {
      code: Code.Unsupported,
    });
    await assert.rejects(x.continuity("w"), { code: Code.Unsupported });
    await assert.rejects(x.resume(auto("e"), {}), { code: Code.Unsupported });
  });

  for (const [weak, check, want] of [
    ["ignores_persist", "executor", /acknowledged before recovery metadata/],
    ["replaces", "executor", /launched replacement/],
    ["forgets_inputs", "inject", /consumption proof/],
    ["sweeps_known", "sweep", /removed known/],
  ] as const)
    it(`fails the ${check} check when it ${weak.replaceAll("_", " ")}`, async () => {
      const ref = reference(weak);
      const h = await testHost(ref.ext);
      after(() => h.close());
      const x = h.executor("ref");
      const run =
        check === "executor"
          ? checkExecutor(x, auto("execution"))
          : check === "inject"
            ? checkInjectExecutor({
                executor: x,
                request: testRunRequest({ executionId: "inject-execution" }),
                finish: async () => ref.finish("inject-execution"),
              })
            : checkStateSweeper({
                executor: x,
                known: auto("known"),
                unknown: auto("unknown"),
              });
      await assert.rejects(run, want);
    });

  it("ends the turn on any call whose result parks the run", async () => {
    const belt = await TestToolbelt.start(["notes.ask"]);
    after(() => belt.close());
    const h = await testHost(reference().ext);
    after(() => h.close());
    const request = auto("turn", {
      config: {
        auto: true,
        calls: ["notes.lookup", "notes.ask", "notes.lookup"],
      },
      context: belt.context,
    });
    await checkTurnEnds({
      executor: h.executor("ref"),
      request,
      belt,
      park: "notes.ask",
    });
    assert.deepEqual(
      belt.calls.map((c) => [c.operation, c.input]),
      [
        ["notes.lookup", { data: {} }],
        ["notes.ask", { data: {} }],
      ],
    );
  });

  it("fails the turn check when it keeps calling after a parked result", async () => {
    const belt = await TestToolbelt.start(["notes.ask"]);
    after(() => belt.close());
    const h = await testHost(reference("keeps_calling").ext);
    after(() => h.close());
    const request = auto("turn", {
      config: { auto: true, calls: ["notes.ask", "notes.lookup"] },
      context: belt.context,
    });
    await assert.rejects(
      checkTurnEnds({
        executor: h.executor("ref"),
        request,
        belt,
        park: "notes.ask",
      }),
      /went on calling after notes\.ask/,
    );
  });

  it("refuses an invalid result rather than answering it", async () => {
    const ext = extension("bad", { version: "0" }).executor("bad", {
      capabilities: { toolbelt: "none" },
      run: async (r) => {
        await r.persistRecovery({ schema: "bad.v1", data: {} });
        return {
          wait: async () => ({
            outcome: { kind: "completed" },
            usage: { units: { turns: 1 } },
          }),
        };
      },
      recover: async () => {
        throw new ProtocolError(Code.NotAdoptable);
      },
    });
    const h = await testHost(ext);
    after(() => h.close());
    const run = await h.executor("bad").run(auto("e"), () => {});
    await assert.rejects(run.wait(), { code: Code.Invalid });
  });

  it("carries usage, retry hints and the state directory", async () => {
    let dir = "";
    const ext = extension("jobs", { version: "0" }).executor("jobs", {
      capabilities: { toolbelt: "none" },
      run: async (r, ctx) => {
        dir = ctx.stateDir;
        await r.persistRecovery({ schema: "jobs.v1", data: {} });
        return {
          wait: async () => ({
            outcome: { kind: "failed", summary: "quota" },
            usage: {
              inputTokens: 3,
              cost: 0.5,
              currency: "USD",
              units: { minutes: 2 },
              attribution: { machine: "m1" },
            },
            retry: { resetAt: new Date("2026-10-24T13:00:00Z") },
          }),
        };
      },
      recover: async () => {
        throw new ProtocolError(Code.NotAdoptable);
      },
    });
    const h = await testHost(ext, { stateDir: "/s" });
    after(() => h.close());
    const got = await (
      await h.executor("jobs").run(auto("e"), () => {})
    ).wait();
    assert.equal(dir, "/s/executors/jobs");
    assert.deepEqual(got, {
      outcome: { kind: "failed", summary: "quota" },
      usage: {
        inputTokens: 3,
        cost: 0.5,
        currency: "USD",
        units: { minutes: 2 },
        attribution: { machine: "m1" },
      },
      retry: { resetAt: "2026-10-24T13:00:00.000Z" },
    });
  });

  it("acquires the binding's resource under the run", async () => {
    let acquired: unknown;
    const ext = extension("ws", { version: "0" }).executor("ws", {
      capabilities: { toolbelt: "none", workspace: true },
      run: async (r) => {
        await r.persistRecovery({ schema: "ws.v1", data: {} });
        const res = await r.resources!.acquire({ mode: "fresh" });
        acquired = [
          res.kind,
          res.dir,
          res.setupFailed,
          res.remade,
          res.remadeNote,
          res.snapshot,
          res.movedFrom,
          res.latest,
          res.latestTold,
          res.unmade,
          res.asked,
          res.problem,
          res.unread,
        ];
        return {
          wait: async () => ({
            outcome: { kind: "completed" },
            workspace: { kind: res.kind, ref: res.ref, dir: res.dir, data: {} },
          }),
        };
      },
      recover: async () => {
        throw new ProtocolError(Code.NotAdoptable);
      },
    });
    let mode: string | undefined;
    const h = await testHost(ext, {
      resources: {
        acquire: (p) => {
          mode = p.mode;
          return {
            kind: "dir",
            ref: "r1",
            dir: "/w/r1",
            data: {},
            remade: true,
            remade_note: "Drafts are gone.",
            snapshot: "v2",
            moved_from: "v1",
            latest: "v3",
            latest_told: true,
            unmade: true,
            asked: true,
            problem: "No room.",
            unread: true,
          };
        },
      },
    });
    after(() => h.close());
    const res = await (
      await h
        .executor("ws")
        .run(auto("e", { context: { resources: true } }), () => {})
    ).wait();
    assert.equal(mode, "fresh");
    assert.deepEqual(acquired, [
      "dir",
      "/w/r1",
      false,
      true,
      "Drafts are gone.",
      "v2",
      "v1",
      "v3",
      true,
      true,
      true,
      "No room.",
      true,
    ]);
    assert.equal(res.workspace?.dir, "/w/r1");
  });
});

describe("toolbelt", () => {
  it("refuses every call once one parked the run, without reaching the host", async () => {
    const belt = await TestToolbelt.start(["setup.ask"]);
    after(() => belt.close());
    const tb = new Toolbelt({ endpoint: belt.endpoint, token: belt.token });
    const out = await tb.operation(
      "setup.ask",
      { question: "which repo?" },
      { requestId: "r1" },
    );
    assert.equal(out.wait?.description, "parked by setup.ask");
    assert.deepEqual(tb.ended, {
      operation: "setup.ask",
      by: "wait",
      wait: out.wait,
      summary: "parked by setup.ask",
    });
    await assert.rejects(tb.operation("notes.lookup", {}), TurnEnded);
    await assert.rejects(tb.declareOutcome("completed", "done"), TurnEnded);
    assert.deepEqual(
      belt.calls.map((c) => [c.operation, c.requestId]),
      [["setup.ask", "r1"]],
    );
  });

  it("ends the turn on the core wait and on a declared outcome", async () => {
    const belt = await TestToolbelt.start();
    after(() => belt.close());
    const a = new Toolbelt({ endpoint: belt.endpoint, token: belt.token });
    await a.wait({ description: "the review" });
    assert.equal(a.ended?.by, "wait");
    const b = new Toolbelt({ endpoint: belt.endpoint, token: belt.token });
    await b.declareOutcome("completed", "shipped");
    assert.deepEqual(b.ended, {
      operation: "declare_outcome",
      by: "declare_outcome",
      summary: "shipped",
    });
    await assert.rejects(b.readContext(), TurnEnded);
  });

  it("reads the host's token file at each call, and reports refusals", async () => {
    const belt = await TestToolbelt.start();
    after(() => belt.close());
    const dir = await mkdtemp(join(tmpdir(), "sdk-token-"));
    after(() => rm(dir, { recursive: true, force: true }));
    const file = join(dir, "token");
    await writeFile(file, JSON.stringify({ token_id: "t1", token: "stale" }));
    await chmod(file, 0o600);
    const tb = toolbelt({
      config: {},
      toolbelt_endpoint: belt.endpoint,
      toolbelt_token_file: file,
    })!;
    await assert.rejects(
      tb.readContext(),
      (err: unknown) =>
        err instanceof ToolbeltError &&
        err.status === 401 &&
        err.code === "unauthorized",
    );
    await writeFile(file, `${belt.token}\n`);
    assert.deepEqual(await tb.readContext(), { schema: "", data: {} });
    assert.equal(toolbelt({ config: {} }), undefined);
  });

  it("refuses an endpoint that isn't a Unix socket or https", () => {
    for (const endpoint of ["unix://relative", "http://host", "https://h/?q=1"])
      assert.throws(() => new Toolbelt({ endpoint, token: "x" }));
  });
});
