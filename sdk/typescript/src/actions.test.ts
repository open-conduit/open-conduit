// Actions, requests, panels, annotations, pages and probes as protocol/sdk
// serves them, over the test host. The contract checks mirror
// conformance.CheckActions, CheckPanels and CheckRequests, which the
// example package passes against a real host (integration
// TestTSSignoff*); here they hold the SDK's side, with providers that
// break one rule each as the negative controls.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  type ActionCall,
  type ActionsSpec,
  LocalOperator,
  type Panel,
  type RequestInfo,
  panelProblem,
} from "./actions.ts";
import { OperationError, ProtocolError } from "./errors.ts";
import { extension, type Extension } from "./extension.ts";
import { ProbeFailure } from "./probe.ts";
import { t } from "./schema.ts";
import {
  checkActions,
  checkPanels,
  checkRequests,
  testHost,
  testScope,
  testWork,
} from "./testing.ts";
import type { ActionTarget, Work } from "./wire.ts";

interface Signoff {
  subject: string;
  approvers: string[];
  decision?: string;
  by?: string;
  at?: string;
}

const kind = "desk.signoff";
const scope = testScope("s1");
const open = testWork("w1", {
  kind,
  data: { subject: "Ship 2.0", approvers: ["operator:local"] },
});
const decided = testWork("w2", {
  kind,
  data: {
    subject: "Ship 1.9",
    approvers: ["operator:local"],
    decision: "approve",
    by: "operator:local",
    at: "2026-10-24T11:00:00.000Z",
  },
});
const on = (work?: Work): ActionTarget => (work ? { scope, work } : { scope });
const signoff = (t: ActionTarget): Signoff | undefined =>
  t.work?.kind === kind ? (t.work.context.data as Signoff) : undefined;
const choices = ["approve", "reject"];

/** A reference sign-off desk: a Work of kind desk.signoff is decided once, by one of its approvers. */
function reference(o: Partial<ActionsSpec> = {}): ActionsSpec {
  return {
    list: (target) => {
      const s = signoff(target);
      return s && !s.decision
        ? [{ id: "decide", label: "Decide", choices, awaited: true }]
        : [];
    },
    act: (call: ActionCall) => {
      if (call.action !== "decide")
        throw new OperationError("unknown_action", "no such action");
      const s = signoff(call.target);
      if (!s || s.decision)
        throw new OperationError("not_open", "nothing to decide here");
      const by = `${call.caller.kind}:${call.caller.id}`;
      if (!s.approvers.includes(by))
        throw new OperationError("not_an_approver", "you can't decide this");
      if (!choices.includes(call.input))
        throw new OperationError("bad_choice", "approve or reject");
      return {
        event: {
          type: "desk.decided",
          correlation_key: {
            source: "desk",
            external_id: call.target.work!.id,
          },
          data: {
            schema: "desk.decision.v1",
            data: { choice: call.input, by },
          },
        },
        message: `Recorded ${call.input}.`,
      };
    },
    requests: (target): RequestInfo[] => {
      const s = signoff(target);
      if (!s) return [];
      const base = {
        id: target.work!.id,
        label: s.subject,
        responders: s.approvers,
      };
      return s.decision
        ? [
            {
              ...base,
              state: "answered",
              by: s.by!,
              settledAt: new Date(s.at!),
            },
          ]
        : [
            {
              ...base,
              state: "open",
              action: "decide",
              wording: {
                wants: s.subject,
                choices: [
                  { choice: "approve", tone: "affirm" },
                  { choice: "reject", tone: "danger" },
                ],
              },
            },
          ];
    },
    panels: (target): Panel[] => {
      const s = signoff(target);
      if (!s) return [];
      return [
        {
          id: "signoff",
          title: "Sign-off",
          sections: [
            {
              title: s.subject,
              fields: [
                { name: "Approvers", value: s.approvers.join(", ") },
                { name: "Decision", value: s.decision ?? "pending" },
              ],
            },
            ...(s.decision ? [] : [{ actions: ["decide"] }]),
          ],
        },
      ];
    },
    ...o,
  };
}

function desk(spec: ActionsSpec = reference()): Extension {
  return extension("desk", { version: "0.1.0" })
    .family({ type: "desk.decided", re_derivable: false })
    .schema("desk.decision", 1)
    .actions(spec);
}

const stranger = { kind: "slack_user", id: "U9" };

async function provider(spec?: ActionsSpec) {
  const h = await testHost(desk(spec), { scopes: ["s1"] });
  return { h, provider: h.actionProvider() };
}

const actionFixture = async (spec?: ActionsSpec) => ({
  provider: (await provider(spec)).provider,
  available: on(open),
  unavailable: on(),
  action: "decide",
  input: "approve",
  badInput: "maybe",
  caller: LocalOperator,
  stranger,
  eventType: "desk.decided",
});

test("actions, requests and panels are declared once, as registered", () => {
  const m = extension("desk", { version: "0.1.0" })
    .entryType("desk", { config: t.object({}) })
    .workKind(kind)
    .actions({ ...reference(), secretActions: true, entryNamed: true })
    .annotate(() => [])
    .page("signoff", {
      title: "Sign-off",
      entry: "desk",
      workKind: kind,
      start: "request",
      compose: ["decide"],
    }).manifest.provides;
  assert.equal(m.actions, true);
  assert.equal(m.panels, true);
  assert.equal(m.secret_actions, true);
  assert.equal(m.entry_named, true);
  assert.equal(m.annotate, true);
  assert.deepEqual(m.pages, [
    {
      id: "signoff",
      title: "Sign-off",
      entry: "desk",
      work_kind: kind,
      start: "request",
      compose: ["decide"],
    },
  ]);
  const panelsOnly = extension("p", { version: "0.1.0" }).actions({
    panels: () => [],
  }).manifest.provides;
  assert.equal(panelsOnly.actions, undefined);
  assert.equal(panelsOnly.panels, true);
});

test("a registration the host would refuse is refused when it is made", () => {
  const ext = () => extension("desk", { version: "0.1.0" });
  assert.throws(() => ext().actions({ list: () => [] }), /both list and act/);
  assert.throws(() => ext().actions({}), /list and act, or panels/);
  assert.throws(
    () => ext().actions({ panels: () => [], requests: () => [] }),
    /requests need/,
  );
  assert.throws(() => ext().actions(reference()).actions(reference()), /twice/);
  const page = { title: "T", entry: "e", workKind: "k", start: "go" };
  assert.throws(() => ext().page("Bad", page), /page id/);
  assert.throws(() => ext().page("ok", { ...page, start: "Go" }), /start/);
  assert.throws(() => ext().page("ok", { ...page, title: "a\nb" }), /one line/);
  assert.throws(() => ext().page("ok", page).page("ok", page), /twice/);
  const probe = { summary: "s", run: () => ({}) };
  assert.throws(() => ext().probe("Bad_Name", probe), /lower-case/);
  assert.throws(() => ext().probe("ok", { ...probe, summary: " " }), /summary/);
  assert.throws(
    () =>
      ext().probe("ok", {
        ...probe,
        args: [{ name: "a" }, { name: "a" }],
      }),
    /repeats/,
  );
});

test("the reference desk meets the action contract", async () => {
  await checkActions(await actionFixture());
});

test("the reference desk meets the panel contract", async () => {
  await checkPanels({
    provider: (await provider()).provider,
    shown: on(open),
    hidden: on(),
  });
});

test("the reference desk meets the request contract", async () => {
  await checkRequests({
    provider: (await provider()).provider,
    answerable: on(open),
    others: [on(decided), on()],
  });
});

test("the action contract catches each broken rule", async () => {
  const cases: [string, ActionsSpec, RegExp][] = [
    [
      "offered everywhere",
      reference({
        list: () => [{ id: "decide", label: "Decide", choices }],
      }),
      /offered where nothing is outstanding/,
    ],
    [
      "granting a stranger",
      reference({
        act: (c) =>
          reference().act!({ ...c, caller: LocalOperator }, undefined as never),
      }),
      /unrecognised caller not refused/,
    ],
    [
      "planning a new Event each time",
      reference({
        act: (() => {
          let n = 0;
          return (c: ActionCall) => {
            const plan = reference().act!(c, undefined as never) as {
              event: { type: string };
            };
            return { ...plan, message: `call ${++n}` };
          };
        })(),
      }),
      /not deterministic/,
    ],
    [
      "refusing without an authored code",
      reference({
        act: (c) => {
          if (c.caller.kind !== "operator") throw new Error("no");
          return reference().act!(c, undefined as never);
        },
      }),
      /unrecognised caller not refused with an authored code/,
    ],
  ];
  for (const [what, spec, want] of cases)
    await assert.rejects(checkActions(await actionFixture(spec)), want, what);
});

test("the panel contract catches each broken rule", async () => {
  const panels = (fn: ActionsSpec["panels"]) => reference({ panels: fn });
  const cases: [string, ActionsSpec, RegExp][] = [
    [
      "a button for an action not offered",
      panels(() => [
        { id: "p", title: "P", sections: [{ actions: ["escalate"] }] },
      ]),
      /does not list here/,
    ],
    [
      "a panel on the scope",
      panels(() => [{ id: "p", title: "P", sections: [{ text: "hello" }] }]),
      /nothing to show/,
    ],
    [
      "a panel over its limits",
      panels((t) =>
        t.work
          ? [{ id: "p", title: "P", sections: [{ text: "x".repeat(9000) }] }]
          : [],
      ),
      /longer than 8192/,
    ],
    [
      "two panels with one ID",
      panels((t) =>
        t.work
          ? [
              { id: "p", title: "P", sections: [{ text: "a" }] },
              { id: "p", title: "Q", sections: [{ text: "b" }] },
            ]
          : [],
      ),
      /duplicate panel/,
    ],
  ];
  for (const [what, spec, want] of cases)
    await assert.rejects(
      checkPanels({
        provider: (await provider(spec)).provider,
        shown: on(open),
        hidden: on(),
      }),
      want,
      what,
    );
});

test("the request contract catches each broken rule", async () => {
  const requests = (
    fn: (rs: RequestInfo[], t: ActionTarget) => RequestInfo[],
  ) =>
    reference({
      requests: (t, ctx) =>
        fn(reference().requests!(t, ctx) as RequestInfo[], t),
    });
  const cases: [string, ActionsSpec, RegExp][] = [
    [
      "an open request that says who settled it",
      requests((rs) => rs.map((r) => ({ ...r, by: "operator:local" }))),
      /says who settled it/,
    ],
    [
      "a settled request naming its action",
      requests((rs) => rs.map((r) => ({ ...r, action: "decide" }))),
      /settled request w2 names action/,
    ],
    [
      "a request naming an action not offered",
      requests((rs) =>
        rs.map((r) => ({
          ...r,
          action: r.action && "nudge",
          wording: undefined,
        })),
      ),
      /not offered/,
    ],
    [
      "a choice the action doesn't offer",
      requests((rs) =>
        rs.map((r) =>
          r.wording ? { ...r, wording: { choices: [{ choice: "defer" }] } } : r,
        ),
      ),
      /doesn't offer/,
    ],
    [
      "no request where one is answerable",
      requests(() => []),
      /no open request/,
    ],
  ];
  for (const [what, spec, want] of cases)
    await assert.rejects(
      checkRequests({
        provider: (await provider(spec)).provider,
        answerable: on(open),
        others: [on(decided), on()],
      }),
      want,
      what,
    );
});

test("an invocation crosses as its plan, and a refusal as its own code", async () => {
  const { provider: p } = await provider();
  const plan = await p.invoke({
    target: on(open),
    action: "decide",
    input: "reject",
    caller: LocalOperator,
  });
  assert.deepEqual(plan, {
    event: {
      type: "desk.decided",
      correlation_key: { source: "desk", external_id: "w1" },
      data: {
        schema: "desk.decision.v1",
        data: { choice: "reject", by: "operator:local" },
      },
    },
    message: "Recorded reject.",
  });
  await assert.rejects(
    p.invoke({
      target: on(open),
      action: "decide",
      input: "x",
      caller: stranger,
    }),
    (err) => err instanceof OperationError && err.code === "not_an_approver",
  );
  const [settled] = await p.requests(on(decided));
  assert.deepEqual(settled?.settledAt, new Date("2026-10-24T11:00:00.000Z"));
});

test("a plan's host-assigned fields never cross", async () => {
  const { provider: p } = await provider(
    reference({
      act: (c) => {
        const plan = reference().act!(c, undefined as never) as {
          event: Record<string, unknown>;
        };
        return {
          event: { ...plan.event, id: "e1", work_id: "w9" } as never,
        };
      },
    }),
  );
  const plan = await p.invoke({
    target: on(open),
    action: "decide",
    input: "approve",
    caller: LocalOperator,
  });
  assert.equal("id" in plan.event, false);
  assert.equal("work_id" in plan.event, false);
});

test("a secret action needs secretActions, as the host requires", async () => {
  const secret = (secretActions: boolean) =>
    reference({
      secretActions,
      list: () => [{ id: "token", label: "Add token", secret: "TOKEN" }],
    });
  const refused = await provider(secret(false));
  await assert.rejects(refused.provider.actions(on(open)), ProtocolError);
  const declared = await provider(secret(true));
  assert.deepEqual(await declared.provider.actions(on(open)), [
    { id: "token", label: "Add token", secret: "TOKEN" },
  ]);
});

test("an extension without requests or panels shows none", async () => {
  const { provider: p } = await provider({
    list: reference().list!,
    act: reference().act!,
  });
  assert.deepEqual(await p.requests(on(open)), []);
  assert.deepEqual(await p.panels(on(open)), []);
});

test("panel messages carry their times as RFC 3339", async () => {
  const { provider: p } = await provider(
    reference({
      panels: (t) =>
        t.work
          ? [
              {
                id: "chat",
                title: "Chat",
                sections: [
                  {
                    messages: [
                      {
                        from: "participant",
                        text: "Ready?",
                        at: new Date("2026-10-24T12:00:00Z"),
                        choices: ["yes", "no"],
                      },
                    ],
                  },
                ],
              },
            ]
          : [],
    }),
  );
  const [panel] = await p.panels(on(open));
  assert.deepEqual(
    panel?.sections[0]?.messages?.[0]?.at,
    new Date("2026-10-24T12:00:00Z"),
  );
});

test("panelProblem holds a panel to the document limits", () => {
  const ok: Panel = { id: "p", title: "P", sections: [{ text: "hi" }] };
  assert.equal(panelProblem(ok), undefined);
  const bad: [Panel, RegExp][] = [
    [{ ...ok, id: "P" }, /panel id/],
    [{ ...ok, sections: [] }, /0 sections/],
    [{ ...ok, sections: [{}] }, /empty section/],
    [{ ...ok, sections: [{ text: "a\u0007" }] }, /control character/],
    [
      { ...ok, sections: [{ links: [{ label: "x", url: "ftp://h/" }] }] },
      /not an http or https URL/,
    ],
    [
      {
        ...ok,
        sections: [{ table: { columns: ["a", "b"], rows: [["1"]] } }],
      },
      /1 cells for 2 columns/,
    ],
    [{ ...ok, sections: [{ actions: ["go", "go"] }] }, /repeats/],
    [
      {
        ...ok,
        sections: [{ messages: [{ from: "bot" as "note", text: "hi" }] }],
      },
      /not operator, participant or note/,
    ],
    [
      {
        ...ok,
        sections: [{ messages: [{ from: "note", by: "a\nb", text: "hi" }] }],
      },
      /message by/,
    ],
  ];
  for (const [p, want] of bad) assert.match(panelProblem(p) ?? "", want);
});

test("annotations cross as name and value lines", async () => {
  const ext = extension("desk", { version: "0.1.0" }).annotate((w) =>
    w.kind === kind
      ? [
          {
            name: "Decision",
            value: (w.context.data as Signoff).decision ?? "pending",
          },
        ]
      : [],
  );
  const h = await testHost(ext, {});
  assert.deepEqual(await h.annotate(decided), [
    { name: "Decision", value: "approve" },
  ]);
  assert.deepEqual(await h.annotate(testWork("w3")), []);
});

/** A probe that says whether a desk connection's token reads, through the connection it is given. */
function probes(
  kept: { secret?: (name: string) => Promise<string> } = {},
): Extension {
  return extension("desk", { version: "0.1.0" })
    .probe("token", {
      summary: "Whether a desk connection's token is set.",
      args: [
        {
          name: "connection",
          summary: "The desk connection.",
          required: true,
          connection: true,
        },
      ],
      run: async (_args, ctx) => {
        const c = ctx.connection;
        if (c === undefined)
          throw new ProbeFailure("no connection", "invalid_input");
        kept.secret = c.secret;
        const token = await c.secret("token");
        return {
          command: "desk whoami",
          output: { connection: c.id, scope: ctx.scopeId, set: token !== "" },
        };
      },
    })
    .probe("version", {
      summary: "The desk's version.",
      run: () => ({ output: { version: "1.2.3" } }),
    })
    .probe("broken", {
      summary: "Fails with a message that mustn't cross.",
      run: () => {
        throw new Error("token=hunter2 rejected");
      },
    });
}

test("probes are declared with their arguments", () => {
  assert.deepEqual(probes().manifest.provides.probes, [
    {
      name: "token",
      summary: "Whether a desk connection's token is set.",
      args: [
        {
          name: "connection",
          summary: "The desk connection.",
          required: true,
          connection: true,
        },
      ],
    },
    { name: "version", summary: "The desk's version." },
    { name: "broken", summary: "Fails with a message that mustn't cross." },
  ]);
});

test("a probe runs through the connection it is granted, for that run only", async () => {
  const kept: { secret?: (name: string) => Promise<string> } = {};
  const h = await testHost(probes(kept), { scopes: ["s1"] });
  const connection = { id: "desk-prod", type: "desk", secrets: ["token"] };
  assert.deepEqual(
    await h.probe(
      "token",
      { connection: "desk-prod" },
      { scopeId: "s1", connection, values: { token: "t0k" } },
    ),
    {
      command: "desk whoami",
      output: { connection: "desk-prod", scope: "s1", set: true },
    },
  );
  // Without the grant, the probe has no connection and says so.
  assert.deepEqual(await h.probe("token", { connection: "desk-prod" }), {
    error: "no connection",
    code: "invalid_input",
  });
  // The grant ended with the run: a later read under it is refused.
  await assert.rejects(
    kept.secret!("token"),
    (err) => err instanceof ProtocolError && err.code === "unauthorized",
  );
  assert.deepEqual(await h.probe("version"), {
    output: { version: "1.2.3" },
  });
});

test("a probe that takes secrets reads those an operator gave the run, for that run only", async () => {
  const kept: { secret?: (name: string) => Promise<string> } = {};
  const desk = extension("desk", { version: "0.1.0" })
    .probe("look", {
      summary: "What a desk offers.",
      args: [{ name: "token" }],
      secrets: true,
      run: async (args, ctx) => {
        if (ctx.secrets === undefined)
          throw new ProbeFailure("no token was given", "token_needed");
        kept.secret = ctx.secrets.secret;
        const token = await ctx.secrets.secret(args.token ?? "");
        return { output: { names: ctx.secrets.names, set: token === "t0k" } };
      },
    })
    .probe("version", { summary: "The version.", run: () => ({}) });
  assert.equal(desk.manifest.provides.probes?.[0]?.secrets, true);
  const h = await testHost(desk, {});
  assert.deepEqual(
    await h.probe("look", { token: "t" }, { secrets: { t: "t0k" } }),
    { output: { names: ["t"], set: true } },
  );
  await assert.rejects(
    kept.secret!("t"),
    (err) => err instanceof ProtocolError && err.code === "unauthorized",
  );
  // An agent's run is given none, and the probe's own code crosses.
  assert.deepEqual(await h.probe("look", { token: "t" }), {
    error: "no token was given",
    code: "token_needed",
  });
  await assert.rejects(
    h.probe("version", {}, { secrets: { t: "t0k" } }),
    /takes no secrets/,
  );
});

test("a failing probe answers a fixed reason, never a thrown error's text", async () => {
  const h = await testHost(probes(), {});
  assert.deepEqual(await h.probe("broken"), {
    error: "the probe failed",
    code: "failed",
  });
  await assert.rejects(h.probe("token"), /argument connection is required/);
  await assert.rejects(h.probe("version", { x: "1" }), /no argument x/);
  await assert.rejects(
    h.call("probe.serve", { name: "nope" }),
    (err) => err instanceof ProtocolError && err.code === "method_not_found",
  );
});

test("an opening message reaches act only when given", async () => {
  const seen: (string | undefined)[] = [];
  const { provider: p } = await provider(
    reference({
      list: () => [
        {
          id: "decide",
          label: "Start",
          prompt: "which",
          pattern: "#?[0-9]+",
          opening: "What first?",
        },
      ],
      act: (c) => {
        seen.push(c.opening);
        return { event: { type: "desk.decided" } };
      },
    }),
  );
  const [start] = await p.actions(on(open));
  assert.equal(start?.opening, "What first?");
  assert.equal(start?.pattern, "#?[0-9]+");
  const call = {
    target: on(open),
    action: "decide",
    input: "",
    caller: LocalOperator,
  };
  await p.invoke({ ...call, opening: "Set up acme/web" });
  await p.invoke(call);
  assert.deepEqual(seen, ["Set up acme/web", undefined]);
});
