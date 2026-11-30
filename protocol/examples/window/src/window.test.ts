// window over the SDK's test host: its timers armed and fired through the
// weekly recurrence, its wait and dependency filter, the operation and
// start gates, held Work released once the window opens, its wait target,
// passes revoked when a segment ends, and its rendering, each checked as
// the host checks it. The sloppy mode, the negative control, is refused
// where the host refuses it. `make certify` and `make ts-hooks-check`
// cover the packaged binary against a real host.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Code, OperationError, ProtocolError } from "@open-conduit/sdk";
import { type TestHost, testHost, testStart } from "@open-conduit/sdk/testing";
import { build, isOpen, nextSlot } from "./window.ts";

// testStart is a Saturday, 12:00 UTC: sat is open, mon shut.
const sat = { days: [6], start: 10, hours: 4, guard: ["deploy.run"] };
const mon = {
  days: [1],
  start: 9,
  hours: 2,
  guard: ["github.pr.merge"],
  bindings: ["prod"],
};
const monday = "2026-10-26T09:00:00.000Z";

async function serve(
  o: {
    sloppy?: boolean;
    kv?: { namespace: string; key: string; value: string }[];
  } = {},
): Promise<TestHost> {
  let h: TestHost | undefined;
  h = await testHost(build({ ...o, now: () => new Date(h!.now()) }), {
    scopes: ["s1", "s2"],
    ...(o.kv ? { kv: o.kv } : {}),
  });
  await h.configure([
    { scope_id: "s1", type: "window", name: "sat", config: sat },
    { scope_id: "s1", type: "window", name: "mon", config: mon },
  ]);
  return h;
}

const work = {
  id: "w1",
  kind: "deploy.job",
  scope_id: "s1",
  state: "pending",
  correlation_keys: null,
  context: {},
  revision: 1,
  created_at: testStart,
  updated_at: testStart,
};

test("the manifest declares each hook and asks for the gates' permissions", () => {
  const p = build().manifest;
  assert.deepEqual(p.provides.recurrences, ["window.weekly"]);
  assert.deepEqual(p.provides.targets, ["window"]);
  assert.equal(p.provides.dependency_filter, true);
  assert.equal(p.provides.operation_gate, true);
  assert.equal(p.provides.start_gate, true);
  assert.equal(p.provides.segment_end, true);
  assert.equal(p.provides.render, true);
  assert.deepEqual(p.permissions, ["operation.gate", "work.start_gate"]);
});

test("slots are weekly, and a window is open from its start for its hours", () => {
  const at = Date.parse(testStart);
  assert.equal(new Date(nextSlot([1], 9, at)!).toISOString(), monday);
  assert.equal(nextSlot([], 9, at), undefined);
  assert.equal(isOpen(sat, at), true);
  assert.equal(isOpen(mon, at), false);
  assert.equal(isOpen(mon, Date.parse(monday) + 3600_000), true);
  // A window running past midnight is open into the next day.
  assert.equal(
    isOpen(
      { days: [5], start: 22, hours: 4 },
      Date.parse("2026-10-24T01:00:00Z"),
    ),
    true,
  );
});

test("window-arm arms each window's timer, and each firing opens the window and re-arms a week on", async () => {
  const h = await serve();
  await h.task("window-arm");
  // Armed once: arming again is refused as a conflict, which it skips.
  await h.task("window-arm");
  const timers = h.timers().sort((a, b) => (a.timer.id < b.timer.id ? -1 : 1));
  assert.deepEqual(
    timers.map((x) => [x.timer.id, x.timer.fire_at, x.kind]),
    [
      ["window/s1/mon", monday, "window.weekly"],
      ["window/s1/sat", "2026-10-31T10:00:00.000Z", "window.weekly"],
    ],
  );
  h.clock.set(monday);
  const first = await h.fireTimer("window/s1/mon");
  assert.equal(first.occurrence?.event.type, "window.opened");
  assert.deepEqual(first.occurrence?.event.data?.data, {
    window: "mon",
    at: monday,
    hours: 2,
  });
  assert.equal(first.next?.fire_at, "2026-11-02T09:00:00.000Z");
  // Fired late, it still opens the slot that fired and re-arms after now.
  h.clock.set("2026-11-10T00:00:00Z");
  const late = await h.fireTimer("window/s1/mon");
  assert.equal(late.next?.fire_at, "2026-11-16T09:00:00.000Z");
  assert.equal(h.events().length, 2);
  h.close();
});

test("the sloppy recurrence's occurrence from another source is refused, and the timer stays due", async () => {
  const h = await serve({ sloppy: true });
  await h.task("window-arm");
  await assert.rejects(
    h.fireTimer("window/s1/mon"),
    (err) => err instanceof ProtocolError && err.code === Code.Unauthorized,
  );
  assert.equal(h.events().length, 0);
  assert.equal(h.timers().length, 2);
  h.close();
});

test("window.wait waits on the window's key, and its filter counts only the days it names", async () => {
  const h = await serve();
  const out = await h.operation("window.wait", { window: "mon", days: [1] });
  const dep = out.wait?.dependencies?.[0];
  assert.deepEqual(dep?.source_key, {
    source: "window",
    external_id: "s1/mon",
  });
  assert.equal(dep?.alias_type, "window.reached");
  const event = (at: string) => ({
    type: "window.opened",
    source: "window",
    data: { schema: "window.opened.v1", data: { window: "mon", at, hours: 2 } },
  });
  assert.equal(await h.dependencyFilter(dep!.filter, event(monday)), true);
  assert.equal(
    await h.dependencyFilter(dep!.filter, event("2026-10-27T09:00:00.000Z")),
    false,
  );
  // Without days, no filter: every opening counts.
  const any = await h.operation("window.wait", { window: "mon" });
  assert.deepEqual(any.wait?.dependencies?.[0]?.filter, {});
  await assert.rejects(
    h.operation("window.wait", { window: "launch" }),
    (err) => err instanceof OperationError && err.code === "unknown_window",
  );
  h.close();
});

test("the operation gate parks a guarded call while its window is shut, and lets the rest through", async () => {
  const h = await serve();
  const parked = await h.gate({
    operation: "github.pr.merge",
    owner: "github",
  });
  assert.equal(
    parked?.wait.description,
    "Waiting for the mon change window to open",
  );
  assert.deepEqual(parked?.output, {
    schema: "window.gated.v1",
    data: { window: "mon", operation: "github.pr.merge", opens_at: monday },
  });
  // Guarded by an open window, unguarded, or in a scope without windows.
  assert.equal(
    await h.gate({ operation: "deploy.run", owner: "deploy" }),
    undefined,
  );
  assert.equal(
    await h.gate({ operation: "github.pr.view", owner: "github" }),
    undefined,
  );
  assert.equal(
    await h.gate({
      operation: "github.pr.merge",
      owner: "github",
      authority: { scope_id: "s2" },
    }),
    undefined,
  );
  h.close();
});

test("the start gate holds a guarded binding's Work until window-release admits it inside the window", async () => {
  const h = await serve();
  assert.equal(
    await h.admit({ work, binding: "dev", event: { type: "x.y" } }),
    undefined,
  );
  assert.deepEqual(
    await h.admit({ work, binding: "prod", event: { type: "x.y" } }),
    {
      reason: "waiting for the mon change window to open",
    },
  );
  await h.task("window-release");
  assert.deepEqual(h.holds(), {
    w1: "waiting for the mon change window to open",
  });
  h.clock.set("2026-10-26T09:30:00Z");
  await h.task("window-release");
  assert.deepEqual(h.holds(), {});
  assert.deepEqual(h.settled(), { w1: "admitted" });
  assert.equal(h.kvText("window", "held/s1/mon/w1"), undefined);
  h.close();
});

test("a stale held record, with no hold behind it, is dropped and doesn't keep the Work after it held", async () => {
  // w0 sorts first: a hold the gate asked for but the host never recorded.
  const h = await serve({
    kv: [{ namespace: "window", key: "held/s1/mon/w0", value: "w0" }],
  });
  await h.admit({ work, binding: "prod", event: { type: "x.y" } });
  h.clock.set("2026-10-26T09:30:00Z");
  await h.task("window-release");
  assert.deepEqual(h.settled(), { w1: "admitted" });
  assert.equal(h.kvText("window", "held/s1/mon/w0"), undefined);
  assert.equal(h.kvText("window", "held/s1/mon/w1"), undefined);
  h.close();
});

test("a window resolves as a wait target in its scope only, and the sloppy one's foreign type claims nothing", async () => {
  const h = await serve();
  assert.deepEqual(await h.resolveTarget("s1", "window", "mon"), {
    key: { source: "window", external_id: "s1/mon" },
    types: ["window.opened"],
  });
  assert.equal(await h.resolveTarget("s1", "window", "launch"), undefined);
  assert.equal(await h.resolveTarget("s2", "window", "mon"), undefined);
  h.close();
  const sloppy = await serve({ sloppy: true });
  assert.equal(await sloppy.resolveTarget("s1", "window", "mon"), undefined);
  sloppy.close();
});

test("a pass is issued only while its window is open, and revoked when the execution's segment ends", async () => {
  const h = await serve();
  assert.deepEqual(
    (await h.operation("window.pass", { window: "sat" })).output,
    {
      pass: "sdktest-execution/sat",
    },
  );
  await assert.rejects(
    h.operation("window.pass", { window: "mon" }),
    (err) => err instanceof OperationError && err.code === "window_shut",
  );
  const status = async () => (await h.operation("window.status")).output;
  assert.deepEqual(await status(), {
    windows: [
      { name: "mon", open: false },
      { name: "sat", open: true },
    ],
    passes: ["sat"],
  });
  assert.equal(await h.segmentEnded("other-execution"), undefined);
  assert.deepEqual((await status()) as unknown, {
    windows: [
      { name: "mon", open: false },
      { name: "sat", open: true },
    ],
    passes: ["sat"],
  });
  assert.equal(await h.segmentEnded("sdktest-execution"), undefined);
  assert.deepEqual(((await status()) as { passes: string[] }).passes, []);
  h.close();
});

test("window.opened renders as a sentence, and an entry outside the rules is refused", async () => {
  const h = await serve();
  assert.equal(
    await h.render({
      type: "window.opened",
      source: "window",
      data: {
        schema: "window.opened.v1",
        data: { window: "mon", at: monday, hours: 2 },
      },
    }),
    `The mon change window opened at ${monday}, for 2 hour(s).`,
  );
  for (const config of [
    { days: [7], start: 0, hours: 1 },
    { days: [1, 1], start: 0, hours: 1 },
    { days: [1], start: 24, hours: 1 },
    { days: [1], start: 0, hours: 0 },
  ])
    await assert.rejects(
      h.validate("extension", "window", config),
      ProtocolError,
    );
  await h.validate("extension", "window", { days: [], start: 0, hours: 1 });
  h.close();
});
