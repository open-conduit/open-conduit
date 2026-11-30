// The sign-off desk on the SDK's test host: no process, network or real
// clock. The contract checks are the SDK's ports of the conformance suites
// the packaged binary passes under a real host (integration
// TestTSSignoff*).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  type ActionTarget,
  LocalOperator,
  OperationError,
  type Work,
} from "@open-conduit/sdk";
import {
  checkActions,
  checkPanels,
  checkRequests,
  testHost,
  testScope,
  testWork,
} from "@open-conduit/sdk/testing";
import { build, decidedType, kind, requested, type Modes } from "./signoff.ts";

const scope = testScope("s1");
const key = { source: "signoff", external_id: "r1" };
const subject = "Ship 2.0";
const open = testWork("w1", {
  kind,
  correlation_keys: [key],
  data: {
    subject,
    approvers: ["operator:local"],
    requested_by: "operator:local",
  },
});
const decided = testWork("w2", {
  kind,
  data: {
    subject: "Ship 1.9",
    approvers: ["operator:local"],
    requested_by: "",
  },
});
const on = (work?: Work): ActionTarget => (work ? { scope, work } : { scope });
const stranger = { kind: "slack_user", id: "U9" };

async function desk(o: Modes = {}) {
  const h = await testHost(build(o), {
    works: [open, decided],
    events: [
      {
        scopeId: "s1",
        event: {
          type: decidedType,
          work_id: "w2",
          received_at: "2026-10-24T11:00:00.000Z",
          data: {
            schema: "signoff.decision.v1",
            data: { work: "w2", choice: "approve", by: "operator:local" },
          },
        },
      },
    ],
  });
  await h.configure([
    {
      scope_id: "s1",
      type: "signoff",
      name: "signoff",
      config: { approvers: ["operator:local"] },
    },
  ]);
  return { h, provider: h.actionProvider() };
}

const actions = async (o?: Modes) => ({
  provider: (await desk(o)).provider,
  available: on(open),
  unavailable: on(decided),
  action: "decide",
  input: "approve",
  badInput: "maybe",
  caller: LocalOperator,
  stranger,
  eventType: decidedType,
});

test("the desk meets the action, panel and request contracts", async () => {
  await checkActions(await actions());
  const { provider } = await desk();
  await checkPanels({ provider, shown: on(open), hidden: on() });
  await checkRequests({
    provider,
    answerable: on(open),
    others: [on(decided), on()],
  });
});

test("each mode fails the contract its defect breaks", async () => {
  await assert.rejects(
    checkActions(await actions({ lenient: true })),
    /unrecognised caller/,
  );
  const stray = (await desk({ stray: true })).provider;
  await assert.rejects(
    checkPanels({ provider: stray, shown: on(open), hidden: on() }),
    /does not list here/,
  );
  const loose = (await desk({ loose: true })).provider;
  await assert.rejects(
    checkRequests({ provider: loose, answerable: on(open), others: [] }),
    /not offered/,
  );
});

test("asking for a sign-off plans the request the route opens as Work", async () => {
  const { h, provider } = await desk();
  assert.deepEqual(
    (await provider.actions(on())).map((a) => a.id),
    ["request"],
  );
  const plan = await provider.invoke({
    target: on(),
    action: "request",
    input: "  Ship 2.1 ",
    caller: LocalOperator,
  });
  assert.equal(plan.event.type, requested);
  assert.deepEqual(plan.event.data?.data, {
    subject: "Ship 2.1",
    approvers: ["operator:local"],
    requested_by: "operator:local",
  });
  const decision = await h.route("signoff", {
    event: plan.event,
    scope,
    route: { name: "signoff", handler: "signoff", binding: "b", config: {} },
  });
  assert.equal(decision.match, true);
  assert.equal(decision.kind, kind);
  assert.equal(decision.create_id, plan.event.correlation_key?.external_id);
  assert.deepEqual(decision.attach_keys, [plan.event.correlation_key]);
  await assert.rejects(
    provider.invoke({
      target: on(),
      action: "request",
      input: "two\nlines",
      caller: LocalOperator,
    }),
    (err) => err instanceof OperationError && err.code === "bad_subject",
  );
  // A scope without an entry offers nothing to ask.
  const other = { scope: testScope("s2") };
  assert.deepEqual(await provider.actions(other), []);
});

test("a decision is delivered to its Work and read back from its Events", async () => {
  const { h, provider } = await desk();
  const plan = await provider.invoke({
    target: on(open),
    action: "decide",
    input: "reject",
    caller: LocalOperator,
  });
  assert.deepEqual(plan.event.correlation_key, key);
  assert.equal(plan.message, "Rejected.");
  const [settled] = await provider.requests(on(decided));
  assert.equal(settled?.state, "answered");
  assert.equal(settled?.by, "operator:local");
  assert.deepEqual(settled?.settledAt, new Date("2026-10-24T11:00:00.000Z"));
  const [panel] = await provider.panels(on(decided));
  assert.equal(panel?.sections.length, 1);
  assert.deepEqual(await h.annotate(decided), [
    { name: "Sign-off", value: "approve by operator:local" },
  ]);
  assert.deepEqual(await h.annotate(open), [
    { name: "Sign-off", value: "waiting" },
  ]);
});

test("the approver probe reads an approver name", async () => {
  const { h } = await desk();
  assert.deepEqual(await h.probe("approver", { name: "slack_user:U123" }), {
    output: { kind: "slack_user", id: "U123" },
  });
  assert.match(
    (await h.probe("approver", { name: "U123" })).error ?? "",
    /kind:id/,
  );
});

test("the manifest declares the page with what it names", () => {
  const p = build().manifest.provides;
  assert.equal(p.actions, true);
  assert.equal(p.panels, true);
  assert.equal(p.annotate, true);
  assert.deepEqual(
    p.pages?.map((x) => [x.id, x.entry, x.work_kind, x.start, x.route]),
    [["signoff", "signoff", kind, "request", "signoff"]],
  );
  assert.deepEqual(
    p.probes?.map((x) => x.name),
    ["approver"],
  );
});
