// Recurrences, dependency filters, operation and start gates, wait target
// resolvers, segment ends and event rendering, as protocol/sdk serves
// sdk.Extension's Recurrences, Filter, Gate, Start, TargetResolvers,
// SegmentEnded and Render, and the host calls that go with them, over the
// test host. Each host check has a negative control: an extension that
// breaks the rule and is refused, or not asked, as the host refuses it.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Code, OperationError, ProtocolError } from "./errors.ts";
import { extension } from "./extension.ts";
import { t } from "./schema.ts";
import type { RecurrenceFn } from "./hooks.ts";
import { testHost, testStart } from "./testing.ts";
import type { Event, Timer, Work } from "./wire.ts";

function refusedWith(code: string) {
  return (err: unknown) => err instanceof ProtocolError && err.code === code;
}

function base() {
  return extension("acme", { version: "0.1.0" })
    .family({ type: "acme.tick", re_derivable: false })
    .schema("acme.tick", 1);
}

const hour = 3600_000;

function tick(at: string): Event {
  return {
    id: `acme-tick/${at}`,
    type: "acme.tick",
    source: "acme",
    delivery_id: `tick/${at}`,
    data: { schema: "acme.tick.v1", data: { at } },
  };
}

function timerAt(at: string): Timer {
  return { id: "acme-hourly", fire_at: at, event: tick(at) };
}

const later = (at: string, ms: number) =>
  new Date(Date.parse(at) + ms).toISOString();

// Fires every `every` ms from the slot that fired, with the occurrence the
// firing's own slot.
const hourly: RecurrenceFn = ({ spec, fired }) => {
  const every = (spec as { every: number }).every;
  const nextAt = later(fired.fire_at, every);
  return { occurrence: tick(fired.fire_at), next: timerAt(nextAt) };
};

const work: Work = {
  id: "w1",
  scope_id: "s1",
  kind: "acme.job",
  state: "pending",
  correlation_keys: null,
  context: {},
  revision: 1,
  created_at: testStart,
  updated_at: testStart,
};

test("a recurrence is declared, armed through the host and fired with its spec, accepting each occurrence and re-arming", async () => {
  const seen: unknown[] = [];
  const ext = base()
    .recurrence("acme.every", (c) => {
      seen.push(c.spec);
      return hourly(c);
    })
    .task("arm", 60, async ({ host }) => {
      await host.armTimer("s1", timerAt(later(testStart, hour)), {
        kind: "acme.every",
        spec: { every: hour },
      });
    });
  assert.deepEqual(ext.manifest.provides.recurrences, ["acme.every"]);
  const h = await testHost(ext, { scopes: ["s1"] });
  await h.task("arm");
  assert.equal(h.timers().length, 1);
  assert.equal(h.timers()[0]!.timer.revision, 1);
  const first = await h.fireTimer("acme-hourly");
  assert.equal(
    first.occurrence?.event.id,
    `acme-tick/${later(testStart, hour)}`,
  );
  assert.equal(first.next?.fire_at, later(testStart, 2 * hour));
  assert.equal(first.next?.revision, 2);
  await h.fireTimer("acme-hourly");
  assert.deepEqual(seen, [{ every: hour }, { every: hour }]);
  assert.equal(h.events().length, 2);
  h.close();
});

test("a recurrence answering no next ends, one answering no occurrence skips the slot, and a cancel guards the revision", async () => {
  let mode = "skip";
  const ext = base()
    .recurrence("acme.once", (c) =>
      mode === "skip"
        ? { next: timerAt(later(c.fired.fire_at, hour)) }
        : { occurrence: tick(c.fired.fire_at) },
    )
    .task("arm", 60, async ({ host }) => {
      await host.armTimer("s1", timerAt(later(testStart, hour)), {
        kind: "acme.once",
        spec: {},
      });
    })
    .task("cancel-stale", 60, async ({ host }) => {
      await host.cancelTimer("acme-hourly", 1);
    })
    .task("cancel", 60, async ({ host }) => {
      await host.cancelTimer("acme-hourly", 2);
      await host.cancelTimer("no-such-timer", 0);
    });
  const h = await testHost(ext, { scopes: ["s1"] });
  await h.task("arm");
  assert.deepEqual(await h.fireTimer("acme-hourly"), {
    next: { ...timerAt(later(testStart, 2 * hour)), revision: 2 },
  });
  assert.equal(h.events().length, 0);
  await assert.rejects(h.task("cancel-stale"), refusedWith(Code.Conflict));
  await h.task("cancel");
  assert.deepEqual(h.timers(), []);
  // Armed again and fired with no next: the timer is gone.
  await h.task("arm");
  mode = "end";
  const last = await h.fireTimer("acme-hourly");
  assert.equal(last.next, undefined);
  assert.ok(last.occurrence);
  assert.deepEqual(h.timers(), []);
  h.close();
});

test("the host refuses a timer outside the extension's scopes, recurrences or families, and a re-arm over a stale revision", async () => {
  const arm = (scope: string, kind: string, timer: Timer, expected = 0) =>
    base()
      .recurrence("acme.every", hourly)
      .task("arm", 60, async ({ host }) => {
        await host.armTimer(scope, timer, {
          kind,
          spec: { every: hour },
          expected,
        });
      });
  const at = later(testStart, hour);
  const cases: [string, ReturnType<typeof arm>, string][] = [
    ["another scope", arm("s2", "acme.every", timerAt(at)), Code.Unauthorized],
    [
      "an undeclared kind",
      arm("s1", "acme.never", timerAt(at)),
      Code.Undeclared,
    ],
    [
      "another family",
      arm("s1", "acme.every", {
        ...timerAt(at),
        event: { ...tick(at), type: "other.tick" },
      }),
      Code.Unauthorized,
    ],
    [
      "another source",
      arm("s1", "acme.every", {
        ...timerAt(at),
        event: { ...tick(at), source: "other" },
      }),
      Code.Unauthorized,
    ],
    [
      "a stale revision",
      arm("s1", "acme.every", timerAt(at), 3),
      Code.Conflict,
    ],
  ];
  for (const [what, ext, code] of cases) {
    const h = await testHost(ext, { scopes: ["s1"] });
    await assert.rejects(h.task("arm"), refusedWith(code), what);
    assert.deepEqual(h.timers(), [], what);
    h.close();
  }
});

test("a recurrence's answer is checked as the runtime checks it, and a refused firing leaves the timer due", async () => {
  const bad: [string, RecurrenceFn][] = [
    [
      "an occurrence of another family",
      ({ fired }) => ({ occurrence: { ...tick(fired.fire_at), type: "x.y" } }),
    ],
    [
      "an occurrence without a delivery ID",
      ({ fired }) => ({
        occurrence: { ...tick(fired.fire_at), delivery_id: "" },
      }),
    ],
    [
      "an occurrence of an undeclared schema",
      ({ fired }) => ({
        occurrence: { ...tick(fired.fire_at), data: { schema: "acme.x.v1" } },
      }),
    ],
    [
      "a next timer that doesn't fire later",
      ({ fired }) => ({ next: { ...timerAt(fired.fire_at) } }),
    ],
    [
      "a next timer under another ID",
      ({ fired }) => ({
        next: { ...timerAt(later(fired.fire_at, hour)), id: "other" },
      }),
    ],
    [
      "a throw",
      () => {
        throw new Error("no slot");
      },
    ],
  ];
  for (const [what, fn] of bad) {
    const ext = base()
      .recurrence("acme.every", fn)
      .task("arm", 60, async ({ host }) => {
        await host.armTimer("s1", timerAt(later(testStart, hour)), {
          kind: "acme.every",
          spec: {},
        });
      });
    const h = await testHost(ext, { scopes: ["s1"] });
    await h.task("arm");
    await assert.rejects(h.fireTimer("acme-hourly"), ProtocolError, what);
    assert.equal(h.timers()[0]?.timer.revision, 1, what);
    assert.equal(h.events().length, 0, what);
    h.close();
  }
});

test("a recurrence is synchronous: the in-transaction call never waits on the host", async () => {
  const ext = base().recurrence("acme.every", hourly);
  const h = await testHost(ext, { scopes: ["s1"] });
  const out = await h.call("recurrence.next", {
    kind: "acme.every",
    spec: { every: hour },
    fired: timerAt(testStart),
    now: testStart,
  });
  assert.deepEqual(out, {
    occurrence: tick(testStart),
    next: timerAt(later(testStart, hour)),
  });
  await assert.rejects(
    h.call("recurrence.next", {
      kind: "acme.other",
      spec: null,
      fired: timerAt(testStart),
      now: testStart,
    }),
    refusedWith(Code.MethodNotFound),
  );
  h.close();
});

test("a dependency filter is declared and asked about each Event, and an extension without one matches everything", async () => {
  const ext = base()
    .wait("acme.until", {
      summary: "Wait for a tick",
      input: t.object({}),
      handler: () => ({ wait: { types: ["acme.tick"] } }),
    })
    .dependencyFilter(
      (filter, event) =>
        (event.data?.data as { at?: string })?.at ===
        (filter.data as { at?: string })?.at,
    );
  assert.equal(ext.manifest.provides.dependency_filter, true);
  const h = await testHost(ext, { scopes: ["s1"] });
  const filter = { schema: "acme.tick.v1", data: { at: testStart } };
  assert.equal(await h.dependencyFilter(filter, tick(testStart)), true);
  assert.equal(
    await h.dependencyFilter(filter, tick(later(testStart, hour))),
    false,
  );
  h.close();

  // The negative control: without the declaration core never asks.
  const plain = await testHost(base(), { scopes: ["s1"] });
  assert.equal(
    await plain.dependencyFilter(filter, tick(later(testStart, hour))),
    true,
  );
  await assert.rejects(
    plain.call("dependency.filter", { filter, event: tick(testStart) }),
    refusedWith(Code.MethodNotFound),
  );
  plain.close();
});

test("an operation gate asks for its permission, lets calls through, parks them or refuses them, and the host fails closed", async () => {
  const ext = base().operationGate(async (call) => {
    if (call.operation === "github.pr.merge")
      throw new OperationError("needs_approval", "merging needs a person");
    if (call.operation === "github.issue.comment")
      return {
        wait: { types: ["acme.tick"], description: call.wants },
        output: { schema: "acme.tick.v1", data: { at: testStart } },
      };
    if (call.operation === "broken.op") throw new Error("database down");
    if (call.operation === "sloppy.op")
      return {
        wait: { types: ["acme.tick"] },
        output: { schema: "other.v1", data: {} },
      };
    return undefined;
  });
  assert.equal(ext.manifest.provides.operation_gate, true);
  assert.deepEqual(ext.manifest.permissions, ["operation.gate"]);
  const h = await testHost(ext, { scopes: ["s1"] });
  assert.equal(
    await h.gate({ operation: "github.pr.view", owner: "github" }),
    undefined,
  );
  const wait = await h.gate({
    operation: "github.issue.comment",
    owner: "github",
    wants: "comment on the issue",
  });
  assert.equal(wait?.wait.description, "comment on the issue");
  await assert.rejects(
    h.gate({ operation: "github.pr.merge", owner: "github" }),
    (err) => err instanceof OperationError && err.code === "needs_approval",
  );
  for (const operation of ["broken.op", "sloppy.op"])
    await assert.rejects(
      h.gate({ operation, owner: "x" }),
      (err) => err instanceof OperationError && err.code === "gate_failed",
      operation,
    );
  // A call outside the extension's scopes is never asked about.
  assert.equal(
    await h.gate({
      operation: "github.pr.merge",
      owner: "github",
      authority: { scope_id: "s2" },
    }),
    undefined,
  );
  h.close();

  // The negative control: without the permission the host never asks.
  const unpermitted = base().operationGate(() => {
    throw new OperationError("refused", "every call");
  });
  unpermitted.manifest.permissions = [];
  const u = await testHost(unpermitted, { scopes: ["s1"] });
  assert.equal(await u.gate({ operation: "a.b", owner: "a" }), undefined);
  u.close();
});

test("a start gate holds Work until the extension settles it, and only a hold it placed settles", async () => {
  const ext = base()
    .startGate((call) =>
      call.binding === "prod" ? { reason: "needs a person" } : undefined,
    )
    .operation("acme.settle", {
      summary: "Settle a hold",
      input: t.object({
        work: t.string(),
        admit: t.boolean(),
        key: t.optional(t.string()),
      }),
      handler: async (input, { host }) => ({
        event: await host.settleHold(input.work, {
          admit: input.admit,
          reason: "decided",
          key: input.key ?? `settle/${input.work}`,
        }),
      }),
    });
  assert.equal(ext.manifest.provides.start_gate, true);
  assert.deepEqual(ext.manifest.permissions, ["work.start_gate"]);
  const h = await testHost(ext, { scopes: ["s1"] });
  assert.equal(
    await h.admit({ work, binding: "dev", event: tick(testStart) }),
    undefined,
  );
  assert.deepEqual(
    await h.admit({ work, binding: "prod", event: tick(testStart) }),
    { reason: "needs a person" },
  );
  assert.deepEqual(h.holds(), { w1: "needs a person" });
  const out = await h.operation("acme.settle", { work: "w1", admit: true });
  assert.deepEqual(out.output, { event: "sdktest-settle/settle/w1" });
  // The same key again is the same settlement, as the runtime dedupes it.
  assert.deepEqual(
    (await h.operation("acme.settle", { work: "w1", admit: true })).output,
    { event: "sdktest-settle/settle/w1" },
  );
  assert.deepEqual(h.holds(), {});
  assert.deepEqual(h.settled(), { w1: "admitted" });
  // The negative controls: a settled Work under a new key is no longer
  // held, and a key reused for another Work is a conflict.
  await assert.rejects(
    h.operation("acme.settle", { work: "w1", admit: true, key: "again" }),
    refusedWith(Code.NotFound),
  );
  await h.admit({
    work: { ...work, id: "w4" },
    binding: "prod",
    event: tick(testStart),
  });
  await assert.rejects(
    h.operation("acme.settle", { work: "w4", admit: true, key: "settle/w1" }),
    refusedWith(Code.Conflict),
  );
  assert.deepEqual(h.holds(), { w4: "needs a person" });
  // The negative control: a Work the gate never held doesn't settle.
  await assert.rejects(
    h.operation("acme.settle", { work: "w2", admit: false }),
    refusedWith(Code.NotFound),
  );
  // Nor is Work outside the extension's scopes asked about.
  assert.equal(
    await h.admit({
      work: { ...work, id: "w3", scope_id: "s2" },
      binding: "prod",
      event: tick(testStart),
    }),
    undefined,
  );
  h.close();
});

test("a target resolver is declared per kind and asked only in the extension's scopes, for its own families", async () => {
  const ext = base()
    .target("tick", ({ name }) =>
      name === "hourly"
        ? {
            key: { source: "acme", external_id: "hourly" },
            types: ["acme.tick"],
          }
        : name === "foreign"
          ? {
              key: { source: "acme", external_id: "f" },
              types: ["github.pr.merged"],
            }
          : undefined,
    )
    .task("ask", 60, async ({ host }) => {
      const found = await host.waitTarget("s1", "job", "nightly");
      if (found?.types[0] !== "schedule.fired") throw new Error("unresolved");
      if ((await host.waitTarget("s1", "job", "none")) !== undefined)
        throw new Error("resolved a target nobody has");
    });
  assert.deepEqual(ext.manifest.provides.targets, ["tick"]);
  const h = await testHost(ext, {
    scopes: ["s1"],
    waitTargets: (_scope, kind, name) =>
      kind === "job" && name === "nightly"
        ? {
            key: { source: "schedule", external_id: "nightly" },
            types: ["schedule.fired"],
          }
        : undefined,
  });
  assert.deepEqual(await h.resolveTarget("s1", "tick", "hourly"), {
    key: { source: "acme", external_id: "hourly" },
    types: ["acme.tick"],
  });
  assert.equal(await h.resolveTarget("s1", "tick", "none"), undefined);
  await h.task("ask");
  // The negative controls: another family, another scope, another kind.
  assert.equal(await h.resolveTarget("s1", "tick", "foreign"), undefined);
  assert.equal(await h.resolveTarget("s2", "tick", "hourly"), undefined);
  assert.equal(await h.resolveTarget("s1", "job", "hourly"), undefined);
  h.close();
});

test("a segment end is declared and told each execution, and what it throws never reaches the host's settle", async () => {
  const ended: string[] = [];
  const ext = base().onSegmentEnd((execution) => {
    ended.push(execution);
    if (execution === "e2") throw new Error("revoke failed");
  });
  assert.equal(ext.manifest.provides.segment_end, true);
  const h = await testHost(ext);
  assert.equal(await h.segmentEnded("e1"), undefined);
  assert.ok((await h.segmentEnded("e2")) instanceof ProtocolError);
  assert.deepEqual(ended, ["e1", "e2"]);
  h.close();
  const plain = await testHost(base());
  assert.equal(await plain.segmentEnded("e1"), undefined);
  await assert.rejects(
    plain.call("segment.ended", { execution_id: "e1" }),
    refusedWith(Code.MethodNotFound),
  );
  plain.close();
});

test("a Work erasure is declared and told the Work, its keys and its attempts, and a failure reaches the host", async () => {
  const told: unknown[] = [];
  const ext = base().onWorkErased((erased) => {
    told.push(erased);
    if (erased.workId === "w2") throw new Error("the disk is full");
    if (erased.workId === "w1")
      return { eventsOn: [{ source: "tick", external_id: "question/1" }] };
  });
  assert.equal(ext.manifest.provides.work_erased, true);
  const h = await testHost(ext);
  const keys = [{ source: "tick", external_id: "thread" }];
  assert.deepEqual(
    await h.workErased({
      workId: "w1",
      scopeId: "s1",
      keys,
      executionIds: ["e1"],
    }),
    [{ source: "tick", external_id: "question/1" }],
  );
  assert.deepEqual(await h.workErased({ workId: "w3", scopeId: "s1" }), []);
  await assert.rejects(h.workErased({ workId: "w2", scopeId: "s1" }));
  assert.deepEqual(told, [
    { workId: "w1", scopeId: "s1", keys, executionIds: ["e1"] },
    { workId: "w3", scopeId: "s1", keys: [], executionIds: [] },
    { workId: "w2", scopeId: "s1", keys: [], executionIds: [] },
  ]);
  h.close();
  const plain = await testHost(base());
  assert.equal(
    await plain.workErased({ workId: "w1", scopeId: "s1" }),
    undefined,
  );
  await assert.rejects(
    plain.call("work.erased", { work_id: "w1", scope_id: "s1" }),
    refusedWith(Code.MethodNotFound),
  );
  plain.close();
});

test("render is declared and renders its own families, falling back to the host's rendering otherwise", async () => {
  const ext = base()
    .render((e) =>
      e.type === "acme.tick"
        ? `Tick at ${(e.data?.data as { at: string }).at}`
        : undefined,
    )
    .task("own", 60, async ({ host }) => {
      if ((await host.renderOwned(tick(testStart))) !== "rendered")
        throw new Error("not rendered by its owner");
    });
  assert.equal(ext.manifest.provides.render, true);
  const h = await testHost(ext, { renderOwned: () => "rendered" });
  assert.equal(await h.render(tick(testStart)), `Tick at ${testStart}`);
  // The negative controls: another family, an unreadable payload.
  assert.equal(
    await h.render({ ...tick(testStart), type: "github.pr.merged" }),
    undefined,
  );
  assert.equal(
    await h.render({ ...tick(testStart), data: { schema: "acme.tick.v9" } }),
    undefined,
  );
  await h.task("own");
  h.close();
});

test("describe is declared and describes its own families, falling back to the type otherwise", async () => {
  const ext = base().describe((e, work) =>
    e.type === "acme.tick"
      ? {
          speaker: "work",
          summary: `ticked for ${work.id}`,
          links: [{ label: "Clock", url: "https://example.com/clock" }],
        }
      : undefined,
  );
  assert.equal(ext.manifest.provides.describe_events, true);
  const h = await testHost(ext);
  const work = {
    id: "w1",
    scope_id: "eng",
    kind: "acme.work",
    state: "running",
    correlation_keys: null,
    context: {},
    revision: 1,
    created_at: testStart,
    updated_at: testStart,
  };
  assert.deepEqual(await h.describe(tick(testStart), work), {
    event_id: tick(testStart).id,
    speaker: "work",
    summary: "ticked for w1",
    links: [{ label: "Clock", url: "https://example.com/clock" }],
  });
  // The negative control: another family.
  assert.equal(
    await h.describe({ ...tick(testStart), type: "github.pr.merged" }, work),
    undefined,
  );
  h.close();
});

test("act, actions and requests need the action.submit permission and the extension's scopes", async () => {
  const submitted: unknown[] = [];
  const ext = extension("desk", {
    version: "0.1.0",
    permissions: ["action.submit"],
  }).task("press", 60, async ({ host }) => {
    const offers = await host.actions("s1", "w1");
    const requests = await host.requests("s1", "w1");
    const r = await host.act({
      scopeId: "s1",
      workId: "w1",
      action: offers[0]!.id,
      input: "yes",
      caller: "U123",
      key: "press-1",
    });
    if (requests.length !== 1 || r.message !== "approved" || !r.added)
      throw new Error("unexpected answer");
    const again = await host.act({
      scopeId: "s1",
      workId: "w1",
      action: offers[0]!.id,
      caller: "U123",
      key: "press-1",
    });
    if (again.added) throw new Error("a retry added another Event");
  });
  const actions = {
    offers: () => [{ provider: "human", id: "approve", label: "Approve" }],
    requests: () => [
      {
        provider: "human",
        id: "r1",
        label: "Approve the merge",
        state: "open",
      },
    ],
    submit: (call: unknown) => {
      submitted.push(call);
      return {
        event: { type: "human.answered", data: { data: { ok: true } } },
        message: "approved",
      };
    },
  };
  const h = await testHost(ext, { scopes: ["s1"], actions });
  await h.task("press");
  assert.deepEqual(submitted[0], {
    scopeId: "s1",
    workId: "w1",
    provider: "",
    action: "approve",
    input: "yes",
    caller: { kind: "desk", id: "U123" },
    key: "press-1",
  });
  assert.equal(h.events().length, 1);
  h.close();

  // The negative controls: no permission, another scope.
  const unpermitted = extension("desk", { version: "0.1.0" }).task(
    "press",
    60,
    async ({ host }) => {
      await host.act({
        scopeId: "s1",
        action: "approve",
        caller: "U1",
        key: "k",
      });
    },
  );
  const u = await testHost(unpermitted, { scopes: ["s1"], actions });
  await assert.rejects(u.task("press"), refusedWith(Code.Undeclared));
  u.close();
  const elsewhere = extension("desk", {
    version: "0.1.0",
    permissions: ["action.submit"],
  }).task("press", 60, async ({ host }) => {
    await host.act({
      scopeId: "s2",
      action: "approve",
      caller: "U1",
      key: "k",
    });
  });
  const e = await testHost(elsewhere, { scopes: ["s1"], actions });
  await assert.rejects(e.task("press"), refusedWith(Code.Unauthorized));
  e.close();
});

test("work.cancel cancels only Work of the extension's own kinds, and scope.authorize asks only from its scopes", async () => {
  const ext = base()
    .route("acme", { match: () => ({ match: false }) })
    .workKind("acme.job")
    .task("cancel", 60, async ({ host }) => {
      await host.cancelWork("w1", { reason: "superseded", key: "k1" });
    })
    .task("cancel-foreign", 60, async ({ host }) => {
      await host.cancelWork("w9", { reason: "nope", key: "k2" });
    })
    .task("authorize", 60, async ({ host }) => {
      if ((await host.authorize("read", "s1", "s2")) !== undefined)
        throw new Error("read refused");
      if ((await host.authorize("file", "s1", "s2")) !== "not granted")
        throw new Error("file allowed");
    })
    .task("authorize-elsewhere", 60, async ({ host }) => {
      await host.authorize("read", "s2", "s1");
    });
  const h = await testHost(ext, {
    works: [work, { ...work, id: "w9", kind: "other.job" }],
    authorize: (kind) => (kind === "read" ? undefined : "not granted"),
  });
  await h.task("cancel");
  assert.deepEqual(h.cancelled(), { w1: "superseded" });
  await assert.rejects(
    h.task("cancel-foreign"),
    refusedWith(Code.Unauthorized),
  );
  await h.task("authorize");
  await assert.rejects(
    h.task("authorize-elsewhere"),
    refusedWith(Code.Unauthorized),
  );
  h.close();
});

test("bindingSecrets reads only a binding the host says is the extension's", async () => {
  const ext = base()
    .task("read", 60, async ({ host }) => {
      const v = await host.bindingSecrets("s1", "claude", ["TOKEN", "OTHER"]);
      if (JSON.stringify(v) !== '{"TOKEN":"t"}')
        throw new Error("wrong values");
    })
    .task("read-other", 60, async ({ host }) => {
      await host.bindingSecrets("s1", "codex", ["TOKEN"]);
    });
  const h = await testHost(ext, {
    scopes: ["s1"],
    bindingSecrets: [
      { scopeId: "s1", binding: "claude", values: { TOKEN: "t" } },
    ],
  });
  await h.task("read");
  await assert.rejects(h.task("read-other"), refusedWith(Code.Unauthorized));
  h.close();
});

test("unresolvedBindingSecrets reports only a binding the host says the extension's routes bind", async () => {
  const ext = base()
    .task("check", 60, async ({ host }) => {
      const v = await host.unresolvedBindingSecrets("s1", "session", ["model"]);
      if (
        JSON.stringify(v) !== '[{"name":"openrouter","code":"unknown_secret"}]'
      )
        throw new Error("wrong secrets");
    })
    .task("check-other", 60, async ({ host }) => {
      await host.unresolvedBindingSecrets("s1", "other");
    });
  const h = await testHost(ext, {
    scopes: ["s1"],
    unresolvedBindingSecrets: [
      {
        scopeId: "s1",
        binding: "session",
        secrets: [{ name: "openrouter", code: "unknown_secret" }],
      },
    ],
  });
  await h.task("check");
  await assert.rejects(h.task("check-other"), refusedWith(Code.Unauthorized));
  h.close();
});

test("the host's state and config directories reach every handler", async () => {
  let seen = "";
  const ext = base().task("dirs", 60, ({ host }) => {
    seen = `${host.stateDir} ${host.configDir}`;
  });
  const h = await testHost(ext, {
    stateDir: "/var/acme",
    configDir: "/etc/acme",
  });
  await h.task("dirs");
  assert.equal(seen, "/var/acme /etc/acme");
  h.close();
});
