// The steps executor under the SDK's test host, its jobs real detached
// processes: the lifecycle, inject and state sweep checks the Go suites
// hold it to against a real host (integration TestTSSteps), the turn
// ending on a parked call and resuming from the next step, and its
// negative controls failing their checks.

import assert from "node:assert/strict";
import {
  mkdir,
  mkdtemp,
  readFile,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { after, test } from "node:test";
import {
  TestToolbelt,
  type TestHost,
  checkExecutor,
  checkInjectExecutor,
  checkStateSweeper,
  checkTurnEnds,
  testHost,
  testRunRequest,
} from "@open-conduit/sdk/testing";
import { build } from "./steps.ts";
import { segmentDir } from "./layout.ts";

const main = join(dirname(fileURLToPath(import.meta.url)), "main.ts");
const self = [process.execPath, "--conditions=development", main];

const cleanup: (() => Promise<void> | void)[] = [];
after(async () => {
  for (const c of cleanup.reverse()) await c();
});

async function steps(
  mode?: "hoarding" | "careless",
): Promise<{ h: TestHost; dir: string }> {
  const dir = await realpath(await mkdtemp(join(tmpdir(), "steps-")));
  cleanup.push(() => rm(dir, { recursive: true, force: true }));
  const job = [...self, "job", ...(mode === "careless" ? ["careless"] : [])];
  const ext = build({ job, ...(mode === "hoarding" ? { mode } : {}) });
  const h = await testHost(ext, { executorDirs: { steps: dir } });
  cleanup.push(() => h.close());
  return { h, dir };
}

const request = (id: string, config: unknown, more = {}) =>
  testRunRequest({ executionId: id, config, ...more });

const echo = { steps: [{ run: ["sh", "-c", "echo hello"] }] };

test("passes the lifecycle, inject and state sweep checks", async () => {
  const { h, dir } = await steps();
  const x = h.executor("steps");
  await checkExecutor(x, request("execution", echo));
  const seg = segmentDir(dir, "inject/execution", 1);
  await checkInjectExecutor({
    executor: x,
    request: request("inject/execution", { steps: [], hold: true }),
    ready: () => until(join(seg, "ready")),
    finish: () => writeFile(join(seg, "finish"), ""),
  });
  await checkStateSweeper({
    executor: x,
    known: request("known", echo),
    unknown: request("unknown", echo),
  });
});

test("a failing command fails the attempt, and its output is kept", async () => {
  const { h, dir } = await steps();
  const run = await h.executor("steps").run(
    request("failing", {
      steps: [{ run: ["sh", "-c", "echo said; exit 3"] }, { run: ["true"] }],
    }),
    () => {},
  );
  const r = await run.wait();
  assert.deepEqual(r.outcome, {
    kind: "failed",
    summary: "step 1: sh exited 3",
  });
  assert.deepEqual(r.usage, {
    units: { commands: 1 },
    attribution: { executor: "steps" },
  });
  assert.equal(
    await readFile(join(segmentDir(dir, "failing", 1), "output.log"), "utf8"),
    "said\n",
  );
});

test("a parked call ends the turn, and resume carries on from the next step", async () => {
  const belt = await TestToolbelt.start(["notes.ask"]);
  cleanup.push(() => belt.close());
  const { h, dir } = await steps();
  const x = h.executor("steps");
  const config = {
    steps: [
      { call: "notes.lookup", input: { id: "a" } },
      { call: "notes.ask", input: { question: "which?" } },
      { run: ["sh", "-c", 'cat "$STEPS_INPUTS" > seen.json'] },
      { call: "notes.lookup", input: { id: "b" } },
    ],
  };
  const r = request("turn", config, { context: belt.context });
  await checkTurnEnds({ executor: x, request: r, belt, park: "notes.ask" });
  assert.deepEqual(
    belt.calls.map((c) => [c.operation, c.input, c.requestId]),
    [
      ["notes.lookup", { data: { id: "a" } }, "turn/1/0"],
      ["notes.ask", { data: { question: "which?" } }, "turn/1/1"],
    ],
  );

  let state: unknown;
  const wake = { id: "answer", type: "notes.answered" };
  const resumed = await x.resume(
    request("turn", config, {
      context: belt.context,
      epoch: 2,
      trigger: wake,
    }),
    { schema: "steps.run.v1", data: { execution: "turn", segment: 1 } },
    (s) => {
      state = s;
    },
  );
  assert.deepEqual(state, {
    schema: "steps.run.v1",
    data: { execution: "turn", segment: 2 },
  });
  const done = await resumed.wait();
  assert.deepEqual(done.outcome, { kind: "completed", summary: "ran 4 steps" });
  assert.deepEqual(
    belt.calls.slice(2).map((c) => [c.operation, c.requestId]),
    [["notes.lookup", "turn/2/3"]],
  );
  const seen = JSON.parse(
    await readFile(join(segmentDir(dir, "turn", 2), "seen.json"), "utf8"),
  );
  assert.deepEqual(seen, [wake]);
});

test("its careless mode fails the turn check", async () => {
  const belt = await TestToolbelt.start(["notes.ask"]);
  cleanup.push(() => belt.close());
  const { h } = await steps("careless");
  const r = request(
    "turn",
    { steps: [{ call: "notes.ask" }, { call: "notes.lookup" }] },
    { context: belt.context },
  );
  await assert.rejects(
    checkTurnEnds({
      executor: h.executor("steps"),
      request: r,
      belt,
      park: "notes.ask",
    }),
    /went on calling after notes\.ask/,
  );
});

test("its hoarding mode fails the state sweep check", async () => {
  const { h } = await steps("hoarding");
  await assert.rejects(
    checkStateSweeper({
      executor: h.executor("steps"),
      known: request("known", echo),
      unknown: request("unknown", echo),
    }),
    /did not report unknown removed/,
  );
});

test("refuses a step that is neither a command nor a call", async () => {
  const { h } = await steps();
  await h.validate("executor", "steps", echo);
  for (const steps of [[{}], [{ run: [] }], [{ run: ["x"], call: "y.z" }]])
    await assert.rejects(h.validate("executor", "steps", { steps }), {
      code: "invalid",
    });
});

test("stop ends a held job and is fenced by a newer epoch", async () => {
  const { h, dir } = await steps();
  const x = h.executor("steps");
  const seg = segmentDir(dir, "held", 1);
  await x.run(request("held", { steps: [], hold: true }), () => {});
  await until(join(seg, "ready"));
  await assert.rejects(x.stop("held", 0), { code: "conflict" });
  await x.stop("held", 1);
  await assert.rejects(x.inject("held", { id: "late", type: "x" }), {
    code: "not_accepting",
  });
});

test("names its resource mode, playbook and version probe, and adapts a folder's binding", async () => {
  const { h } = await steps();
  const x = h.executor("steps");
  assert.equal(
    await x.resourceMode({ ...echo, workspace_mode: "fresh" }),
    "fresh",
  );
  assert.equal(await x.resourceMode(echo), "");
  assert.equal(await x.playbook({ ...echo, playbook: "deploy" }), "deploy");
  assert.deepEqual(await x.versionProbe(echo), {
    argv: ["sh", "-c", 'command -v -- "$0"', "sh"],
    env: [],
  });
  assert.equal(
    await x.versionProbe({ steps: [{ call: "notes.lookup" }] }),
    undefined,
  );
  assert.deepEqual(
    await x.folderConfig({ ...echo, dir: "web" }, "/repo", true),
    {
      ...echo,
      dir: "/repo/web",
    },
  );
  assert.deepEqual(await x.folderConfig(echo, "/repo", false), {
    ...echo,
    dir: "/repo",
  });
  // With a resource, the workspace is where the commands run.
  assert.deepEqual(await x.folderConfig(echo, "/repo", true), echo);
  // Negative controls: a relative dir outside a folder, and an unknown mode.
  await assert.rejects(
    h.validate("executor", "steps", { ...echo, dir: "web" }),
    {
      code: "invalid",
    },
  );
  await assert.rejects(
    h.validate("executor", "steps", { ...echo, workspace_mode: "loose" }),
    { code: "invalid" },
  );
});

test("runs its commands in the binding's workspace or dir, with its playbook", async () => {
  const work = await realpath(await mkdtemp(join(tmpdir(), "steps-ws-")));
  cleanup.push(() => rm(work, { recursive: true, force: true }));
  const dir = await realpath(await mkdtemp(join(tmpdir(), "steps-state-")));
  cleanup.push(() => rm(dir, { recursive: true, force: true }));
  const modes: (string | undefined)[] = [];
  const h = await testHost(build({ job: [...self, "job"] }), {
    executorDirs: { steps: dir },
    resources: {
      acquire: (p) => {
        modes.push(p.mode);
        return { kind: "dir", ref: "w1", dir: join(work, "ws"), data: {} };
      },
    },
  });
  cleanup.push(() => h.close());
  await mkdir(join(work, "ws"));
  await mkdir(join(work, "plain"));
  const x = h.executor("steps");
  const pwd = {
    steps: [
      { run: ["sh", "-c", 'pwd > here; echo "$STEPS_PLAYBOOK" >> here'] },
    ],
    playbook: "deploy",
  };
  const r = await x.run(
    request(
      "in-ws",
      { ...pwd, workspace_mode: "work" },
      {
        context: { resources: true, playbook_dir: "/playbooks" },
      },
    ),
    () => {},
  );
  assert.equal((await r.wait()).outcome.kind, "completed");
  assert.deepEqual(modes, ["work"]);
  assert.equal(
    await readFile(join(work, "ws", "here"), "utf8"),
    `${join(work, "ws")}\n/playbooks/skills/deploy/SKILL.md\n`,
  );
  const plain = await x.run(
    request("in-dir", { ...pwd, dir: join(work, "plain") }),
    () => {},
  );
  assert.equal((await plain.wait()).outcome.kind, "completed");
  assert.equal(
    await readFile(join(work, "plain", "here"), "utf8"),
    `${join(work, "plain")}\n\n`,
  );
});

test("a resumed segment acquires its workspace again rather than trusting the last one's", async () => {
  const belt = await TestToolbelt.start(["notes.ask"]);
  cleanup.push(() => belt.close());
  const work = await realpath(await mkdtemp(join(tmpdir(), "steps-ws-")));
  cleanup.push(() => rm(work, { recursive: true, force: true }));
  const dir = await realpath(await mkdtemp(join(tmpdir(), "steps-state-")));
  cleanup.push(() => rm(dir, { recursive: true, force: true }));
  await mkdir(join(work, "first"));
  await mkdir(join(work, "moved"));
  // The provider's answer changes between segments, as it would if the
  // lease were reconciled: the resumed segment must run where it says now.
  let at = "first";
  const acquired: string[] = [];
  const h = await testHost(build({ job: [...self, "job"] }), {
    executorDirs: { steps: dir },
    resources: {
      acquire: (p) => {
        acquired.push(p.mode ?? "");
        return { kind: "dir", ref: "w1", dir: join(work, at), data: {} };
      },
    },
  });
  cleanup.push(() => h.close());
  const x = h.executor("steps");
  const config = {
    steps: [{ call: "notes.ask" }, { run: ["sh", "-c", "pwd > here"] }],
    workspace_mode: "work",
  };
  const context = { ...belt.context, resources: true };
  const first = await x.run(request("moving", config, { context }), () => {});
  assert.equal((await first.wait()).outcome.kind, "waiting");
  at = "moved";
  const resumed = await x.resume(
    request("moving", config, { context, epoch: 2 }),
    { schema: "steps.run.v1", data: { execution: "moving", segment: 1 } },
    () => {},
  );
  assert.equal((await resumed.wait()).outcome.kind, "completed");
  assert.deepEqual(acquired, ["work", "work"]);
  assert.equal(
    await readFile(join(work, "moved", "here"), "utf8"),
    `${join(work, "moved")}\n`,
  );
});

/** Resolves once path exists; the job writes it within moments of starting. */
async function until(path: string): Promise<void> {
  for (let i = 0; i < 2000; i++) {
    try {
      await readFile(path);
      return;
    } catch {
      await new Promise((r) => setTimeout(r, 10));
    }
  }
  throw new Error(`timed out waiting for ${path}`);
}
