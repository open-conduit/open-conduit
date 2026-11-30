// tally over the SDK's test host: its exporter, metrics and sink keeping
// counts in KV, tally.counts answering only the caller's scope, tally.mark
// capturing an event, and the run layer, checked as the host checks it.
// The sloppy mode, the negative control, is refused where the host
// refuses it. `make certify` and `make ts-telemetry-check` cover the
// packaged binary against a real host.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Code, ProtocolError } from "@open-conduit/sdk";
import { testHost, testStart } from "@open-conduit/sdk/testing";
import { build } from "./tally.ts";

async function serve(o: { sloppy?: boolean } = {}) {
  const host = await testHost(build(o));
  await host.configure([
    { scope_id: "s1", type: "tally", name: "tally", config: { label: "ci" } },
    { scope_id: "s2", type: "tally", name: "tally", config: {} },
  ]);
  return host;
}

const owner = { scope_id: "s1", work_id: "w1", execution_id: "e1" };

function record(name: string, scope_id?: string) {
  return {
    name,
    at: testStart,
    correlation: {
      ...(scope_id ? { scope_id } : {}),
      event_id: "ev1",
      trace_id: "t1",
    },
  };
}

test("the manifest declares an exporter, a run environment and the telemetry permissions", () => {
  const m = build().manifest;
  assert.equal(m.provides.exporters, true);
  assert.equal(m.provides.run_environment, true);
  assert.deepEqual(m.permissions?.toSorted(), [
    "telemetry.capture",
    "telemetry.metrics",
    "telemetry.sink",
  ]);
});

test("records and events are counted per scope, and tally.counts answers the caller's own", async (t) => {
  const host = await serve();
  t.after(() => host.close());
  await host.exportTelemetry([
    record("execution.started", "s1"),
    record("execution.started", "s1"),
    record("execution.finished", "s1"),
    record("execution.started", "s2"),
    record("ingress.scan"),
  ]);
  await host.sink({ scopeId: "s1", name: "agent_turn" });
  await host.sink({ name: "daemon_started" });

  const s1 = await host.operation("tally.counts", {}, { scope_id: "s1" });
  assert.deepEqual(s1.output, {
    records: { "execution.started": 2, "execution.finished": 1 },
    events: { agent_turn: 1 },
  });
  const s2 = await host.operation("tally.counts", {}, { scope_id: "s2" });
  assert.deepEqual(s2.output, {
    records: { "execution.started": 1 },
    events: {},
  });
  // What isn't about a scope is kept, but no scope's agent reads it.
  assert.equal(host.kvText("tally", "records/-"), '{"ingress.scan":1}');
  assert.equal(host.kvText("tally", "events/-"), '{"daemon_started":1}');
});

test("metrics keep each instrument's latest value", async (t) => {
  const host = await serve();
  t.after(() => host.close());
  await host.exportMetrics([
    {
      name: "open_conduit.work.started",
      kind: "sum",
      monotonic: true,
      points: [
        { time: testStart, value: 2, attributes: { pool: "a" } },
        { time: testStart, value: 3, attributes: { pool: "b" } },
      ],
    },
    {
      name: "open_conduit.execution.duration",
      kind: "histogram",
      points: [{ time: testStart, count: 4, sum: 9 }],
    },
  ]);
  await host.exportMetrics([
    {
      name: "open_conduit.work.started",
      kind: "sum",
      points: [{ time: testStart, value: 7 }],
    },
  ]);
  assert.deepEqual(JSON.parse(host.kvText("tally", "metrics") ?? "{}"), {
    "open_conduit.work.started": 7,
    "open_conduit.execution.duration": 4,
  });
  assert.equal(
    (await host.check("tally")).detail,
    "2 scope(s) configured, 2 instrument(s) seen",
  );
});

test("tally.mark captures a named event in the caller's scope", async (t) => {
  const host = await serve();
  t.after(() => host.close());
  await host.operation(
    "tally.mark",
    { name: "release_cut" },
    { scope_id: "s1", work_id: "w1" },
  );
  assert.deepEqual(host.captured(), [
    {
      scope_id: "s1",
      name: "release_cut",
      at: testStart,
      properties: { work: "w1" },
    },
  ]);
  await assert.rejects(
    host.operation("tally.mark", { name: "two\nlines" }, { scope_id: "s1" }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Invalid,
  );
});

test("a run gets its identity in variables and in a file TALLY_FILE names", async (t) => {
  const host = await serve();
  t.after(() => host.close());
  const layer = await host.runEnvironment({
    owner,
    binding: "shell",
    connection: "prod",
    filesDir: "/run/e1/tally",
  });
  assert.deepEqual(layer.env, {
    TALLY_SCOPE: "s1",
    TALLY_WORK: "w1",
    TALLY_EXECUTION: "e1",
    TALLY_BINDING: "shell",
    TALLY_CONNECTION: "prod",
    TALLY_LABEL: "ci",
    TALLY_FILE: "/run/e1/tally/tally.json",
  });
  assert.deepEqual(JSON.parse(layer.files?.["tally.json"] ?? "{}"), {
    scope: "s1",
    work: "w1",
    execution: "e1",
    binding: "shell",
    label: "ci",
  });

  // No files directory: the variables alone. No label: none set.
  assert.deepEqual(
    await host.runEnvironment({
      owner: { ...owner, scope_id: "s2" },
    }),
    {
      env: { TALLY_SCOPE: "s2", TALLY_WORK: "w1", TALLY_EXECUTION: "e1" },
    },
  );
  // A scope with no tally entry gets nothing.
  assert.deepEqual(
    await host.runEnvironment({ owner: { ...owner, scope_id: "s3" } }),
    {},
  );
});

test("the sloppy mode is refused where the host refuses it", async (t) => {
  const host = await serve({ sloppy: true });
  t.after(() => host.close());
  await assert.rejects(
    host.runEnvironment({ owner, filesDir: "/run/e1/tally" }),
    (e: unknown) =>
      e instanceof ProtocolError &&
      e.code === Code.Invalid &&
      /not a plain file name/.test(e.message),
  );
  await assert.rejects(
    host.operation("tally.mark", { name: "release_cut" }, { scope_id: "s1" }),
    (e: unknown) =>
      e instanceof ProtocolError &&
      e.code === Code.Invalid &&
      /scope_id/.test(e.message),
  );
  assert.deepEqual(host.captured(), []);
});
