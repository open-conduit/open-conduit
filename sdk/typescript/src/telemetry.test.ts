// Telemetry exporters, metrics and sinks, telemetry.capture and run
// environments, as protocol/sdk serves sdk.Extension's Exporter, Metrics,
// Sink and RunLayer, over the test host. The host's own checks (a run
// layer's files, the variables it applies, what telemetry.capture
// accepts) each have a negative control here: an extension that breaks
// the rule and is refused, or skipped, as the host refuses or skips it.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Code, ProtocolError } from "./errors.ts";
import { extension } from "./extension.ts";
import { t } from "./schema.ts";
import { appliedEnv, checkRunFiles, MaxRunFiles } from "./telemetry.ts";
import { testHost, testStart } from "./testing.ts";
import type { Metric, Span, TelemetryEvent, TelemetryRecord } from "./wire.ts";

const owner = { scope_id: "s1", work_id: "w1", execution_id: "e1" };

const record: TelemetryRecord = {
  name: "execution.started",
  at: testStart,
  correlation: {
    scope_id: "s1",
    work_id: "w1",
    execution_id: "e1",
    event_id: "ev1",
    executor_binding: "shell",
    trace_id: "t1",
  },
  usage: { input_tokens: 3, cost: 0.5, currency: "USD" },
};

const metric: Metric = {
  name: "open_conduit.work.started",
  kind: "sum",
  monotonic: true,
  points: [{ time: testStart, value: 2, attributes: { pool: "default" } }],
};

const span: Span = {
  trace_id: "0af7651916cd43dd8448eb211c80319c",
  span_id: "b7ad6b7169203331",
  name: "execution.started",
  kind: "internal",
  start: testStart,
  end: testStart,
  attributes: { work_id: { string: "w1" }, attempt: { int: 2 } },
  links: [
    {
      trace_id: "4bf92f3577b34da6a3ce929d0e0e4736",
      span_id: "00f067aa0ba902b7",
    },
  ],
};

function refusedWith(code: string) {
  return (err: unknown) => err instanceof ProtocolError && err.code === code;
}

test("an exporter is declared, gets each batch and is shut down with the extension", async () => {
  const batches: TelemetryRecord[][] = [];
  let shut = 0;
  const ext = extension("acme", { version: "0.1.0" }).exporter({
    export: (records) => {
      batches.push(records);
    },
    shutdown: () => {
      shut++;
      throw new Error("ignored, as the Go SDK ignores it");
    },
  });
  assert.equal(ext.manifest.provides.exporters, true);
  assert.equal(ext.manifest.permissions, undefined);
  const h = await testHost(ext);
  await h.exportTelemetry([record]);
  assert.deepEqual(batches, [[record]]);
  // Go sends a nil batch as null.
  await h.call("telemetry.export", { records: null });
  assert.deepEqual(batches[1], []);
  assert.deepEqual(await h.call("shutdown", {}), {});
  assert.equal(shut, 1);
  await assert.rejects(
    h.exportTelemetry([record]),
    refusedWith(Code.ShuttingDown),
  );
  h.close();
});

test("an exporter's failure reaches the host, and an extension without one is never sent records", async () => {
  const ext = extension("acme", { version: "0.1.0" }).exporter({
    export: () => {
      throw new Error("backend down");
    },
  });
  const h = await testHost(ext);
  await assert.rejects(h.exportTelemetry([record]), ProtocolError);
  h.close();

  const bare = await testHost(extension("bare", { version: "0.1.0" }));
  await assert.rejects(bare.exportTelemetry([record]), /declares no exporter/);
  await assert.rejects(
    bare.call("telemetry.export", { records: [] }),
    refusedWith(Code.MethodNotFound),
  );
  bare.close();
});

test("metrics ask for telemetry.metrics and get each collection", async () => {
  const got: Metric[][] = [];
  const ext = extension("acme", { version: "0.1.0" }).metrics((m) => {
    got.push(m);
  });
  assert.deepEqual(ext.manifest.permissions, ["telemetry.metrics"]);
  const h = await testHost(ext);
  await h.exportMetrics([metric]);
  await h.call("telemetry.metrics", { metrics: null });
  assert.deepEqual(got, [[metric], []]);
  h.close();

  // The negative control: without the permission the host sends nothing.
  const bare = await testHost(extension("bare", { version: "0.1.0" }));
  await assert.rejects(bare.exportMetrics([metric]), /telemetry\.metrics/);
  bare.close();
});

test("traces ask for telemetry.traces and get each batch", async () => {
  const got: Span[][] = [];
  const ext = extension("acme", { version: "0.1.0" }).traces((s) => {
    got.push(s);
  });
  assert.deepEqual(ext.manifest.permissions, ["telemetry.traces"]);
  const h = await testHost(ext);
  await h.exportSpans([span]);
  await h.call("telemetry.traces", { spans: null });
  assert.deepEqual(got, [[span], []]);
  h.close();

  // The negative control: without the permission the host sends nothing.
  const bare = await testHost(extension("bare", { version: "0.1.0" }));
  await assert.rejects(bare.exportSpans([span]), /telemetry\.traces/);
  bare.close();
});

test("a sink asks for telemetry.sink and gets every event; one without the permission gets none", async () => {
  const got: TelemetryEvent[] = [];
  const ext = extension("acme", {
    version: "0.1.0",
    permissions: ["telemetry.sink"],
  }).sink((e) => {
    got.push(e);
  });
  // Asked for once, however it was declared.
  assert.deepEqual(ext.manifest.permissions, ["telemetry.sink"]);
  const h = await testHost(ext);
  assert.equal(
    await h.sink({
      scopeId: "other-scope",
      name: "agent_turn",
      properties: { outcome: "completed" },
    }),
    true,
  );
  assert.equal(await h.sink({ name: "daemon_started" }), true);
  assert.deepEqual(got, [
    {
      scope_id: "other-scope",
      name: "agent_turn",
      at: testStart,
      properties: { outcome: "completed" },
    },
    { name: "daemon_started", at: testStart },
  ]);
  h.close();

  const bare = await testHost(extension("bare", { version: "0.1.0" }));
  assert.equal(await bare.sink({ name: "daemon_started" }), false);
  bare.close();
});

test("each surface is registered once", () => {
  const ext = extension("acme", { version: "0.1.0" })
    .exporter({ export: () => {} })
    .metrics(() => {})
    .sink(() => {})
    .runEnvironment(() => ({}));
  assert.throws(() => ext.exporter({ export: () => {} }), /twice/);
  assert.throws(() => ext.metrics(() => {}), /twice/);
  assert.throws(() => ext.sink(() => {}), /twice/);
  assert.throws(() => ext.runEnvironment(() => ({})), /twice/);
});

function capturing(permissions = ["telemetry.capture"]) {
  return extension("acme", { version: "0.1.0", permissions }).operation(
    "acme.capture",
    {
      input: t.object({
        scope: t.optional(t.string()),
        name: t.string(),
        at: t.optional(t.string()),
        properties: t.optional(t.record(t.any())),
      }),
      handler: async ({ scope, name, at, properties }, { host }) => {
        await host.capture({
          ...(scope === undefined ? {} : { scopeId: scope }),
          name,
          ...(at === undefined ? {} : { at }),
          ...(properties === undefined ? {} : { properties }),
        });
        return {};
      },
    },
  );
}

test("host.capture records an event for a configured scope or the machine", async () => {
  const h = await testHost(capturing(), { scopes: ["s1"] });
  await h.operation("acme.capture", {
    scope: "s1",
    name: "notes_pass",
    properties: { release: "v1" },
  });
  await h.operation("acme.capture", {
    name: "machine_event",
    at: "2026-10-24T11:00:00.000Z",
  });
  assert.deepEqual(h.captured(), [
    {
      scope_id: "s1",
      name: "notes_pass",
      at: testStart,
      properties: { release: "v1" },
    },
    { name: "machine_event", at: "2026-10-24T11:00:00.000Z" },
  ]);
  h.close();
});

test("host.capture is refused as the host refuses it", async () => {
  const h = await testHost(capturing(), { scopes: ["s1"] });
  const refused = async (input: Record<string, unknown>, code: string) => {
    await assert.rejects(h.operation("acme.capture", input), refusedWith(code));
  };
  await refused({ scope: "other-scope", name: "x" }, Code.Unauthorized);
  await refused({ name: "" }, Code.Invalid);
  await refused({ name: "two\nlines" }, Code.Invalid);
  await refused({ name: "x".repeat(129) }, Code.Invalid);
  await refused({ name: "x", properties: { scope: "s1" } }, Code.Invalid);
  await refused(
    { name: "x", properties: { big: "x".repeat(64 << 10) } },
    Code.Invalid,
  );
  assert.deepEqual(h.captured(), []);
  h.close();

  // Without the permission, the host's catalogue refuses the method.
  const bare = await testHost(capturing([]), { scopes: ["s1"] });
  await assert.rejects(
    bare.operation("acme.capture", { name: "x" }),
    refusedWith(Code.Undeclared),
  );
  bare.close();
});

test("a run environment is declared and gets the run the host asks for", async () => {
  const asked: unknown[] = [];
  const ext = extension("acme", { version: "0.1.0" }).runEnvironment((r) => {
    asked.push(r);
    return {
      env: { ACME_WORK: r.owner.work_id, ACME_BINDING: r.binding },
      ...(r.filesDir
        ? { files: { "acme.conf": `work = ${r.owner.work_id}\n` } }
        : {}),
    };
  });
  assert.equal(ext.manifest.provides.run_environment, true);
  const h = await testHost(ext);
  assert.deepEqual(
    await h.runEnvironment({
      owner,
      connection: "prod",
      binding: "shell",
      operations: ["acme.read"],
      filesDir: "/run/e1/acme",
    }),
    {
      env: { ACME_WORK: "w1", ACME_BINDING: "shell" },
      files: { "acme.conf": "work = w1\n" },
    },
  );
  assert.deepEqual(await h.runEnvironment({ owner }), {
    env: { ACME_WORK: "w1", ACME_BINDING: "" },
  });
  assert.deepEqual(asked, [
    {
      owner,
      connection: "prod",
      binding: "shell",
      operations: ["acme.read"],
      filesDir: "/run/e1/acme",
    },
    { owner, connection: "", binding: "", operations: [], filesDir: "" },
  ]);
  h.close();

  // An extension that doesn't declare one has none, and isn't asked.
  const bare = await testHost(extension("bare", { version: "0.1.0" }));
  assert.deepEqual(await bare.runEnvironment({ owner }), {});
  bare.close();
});

test("access is declared, checked and given to operations and the run environment", async () => {
  const seen: unknown[] = [];
  const ext = extension("acme", { version: "0.1.0" })
    .operation("acme.read", {
      input: t.object({}),
      handler: (_, { authority }) => {
        seen.push(authority.access);
        return {};
      },
    })
    .access(
      (config) => {
        if (!Array.isArray((config as { rooms?: unknown }).rooms))
          throw new Error("rooms is required");
      },
      [{ name: "rooms" }],
    )
    .runEnvironment((r) => {
      seen.push(r.access);
      return {};
    });
  assert.deepEqual(ext.manifest.provides.access, {
    fields: [{ name: "rooms" }],
  });
  assert.throws(() => ext.access(() => {}), /twice/);
  const h = await testHost(ext, { scopes: ["s1"] });
  const access = { rooms: ["a"] };
  await h.validate("access", "acme", access);
  await assert.rejects(h.validate("access", "acme", {}));
  await h.operation("acme.read", {}, { access });
  await h.runEnvironment({ owner, access });
  await h.runEnvironment({ owner });
  assert.deepEqual(seen, [access, access, undefined]);
  h.close();
});

test("a run layer the host can't write fails the run; files with nowhere to go are dropped", async () => {
  const layered = (files: Record<string, string>) =>
    extension("acme", { version: "0.1.0" }).runEnvironment(() => ({
      env: { ACME: "1" },
      files,
    }));
  const cases: [string, Record<string, string>][] = [
    ["a path", { "../escape": "x" }],
    ["a dot file name", { ".": "x" }],
    ["a NUL", { "acme.conf": "a\0b" }],
    ["too big", { "acme.conf": "x".repeat((64 << 10) + 1) }],
    [
      "too many",
      Object.fromEntries(
        Array.from({ length: MaxRunFiles + 1 }, (_, i) => [`f${i}`, "x"]),
      ),
    ],
  ];
  for (const [what, files] of cases) {
    assert.notEqual(checkRunFiles(files), undefined, what);
    const h = await testHost(layered(files));
    await assert.rejects(
      h.runEnvironment({ owner, filesDir: "/run/e1/acme" }),
      refusedWith(Code.Invalid),
      what,
    );
    // A run with no directory for files never writes them, so they don't fail it.
    assert.deepEqual(await h.runEnvironment({ owner }), { env: { ACME: "1" } });
    h.close();
  }
  assert.equal(checkRunFiles({ "acme.conf": "x", "a-b_c.d": "" }), undefined);
});

test("the host skips variables it never applies, and a failed layer fails the run", async () => {
  const env = {
    ACME: "1",
    OS_TOKEN: "toolbelt's own",
    os_lower: "also reserved",
    "not-a-name": "x",
    "9LIVES": "x",
    WITH_NUL: "a\0b",
  };
  assert.deepEqual(appliedEnv(env), { ACME: "1" });
  const h = await testHost(
    extension("acme", { version: "0.1.0" }).runEnvironment(() => ({ env })),
  );
  assert.deepEqual(await h.runEnvironment({ owner }), { env: { ACME: "1" } });
  h.close();

  const failing = await testHost(
    extension("acme", { version: "0.1.0" }).runEnvironment(() => {
      throw new Error("vault unreachable");
    }),
  );
  await assert.rejects(failing.runEnvironment({ owner }), ProtocolError);
  failing.close();
});
