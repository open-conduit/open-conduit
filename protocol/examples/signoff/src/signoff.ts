// A sign-off desk: someone asks for a sign-off on a scope, and one of the
// scope's approvers approves or rejects it, from any operator view.
//
// A `signoff` entry names a scope's approvers, each as kind:id (the local
// operator is operator:local). On a scope with one, the request action
// asks for a sign-off: it plans a signoff.requested Event, keyed by the
// request, which the signoff route opens as a Work of kind
// signoff.request carrying the subject and approvers. On that Work, the
// decide action (approve or reject) is offered to its approvers until one
// decides; it plans a signoff.decided Event, which the route delivers to
// the Work. The decision is read back from the Work's own Events, so
// nothing is kept anywhere else, and every listing is the same however
// often it is asked.
//
// The Work shows a panel with the subject, the approvers and the
// decision, and the decide button while it is open; it reports one
// request, open with its action or answered with who decided and when; and
// it is annotated with its decision. The signoff page in the web view
// starts a sign-off from a scope and decides it in one place. The
// approver probe tells a setup session how an approver name reads.

import { createHash } from "node:crypto";
import {
  type ActionCall,
  type ActionPlan,
  type ActionTarget,
  type Context,
  ConfigError,
  type Extension,
  OperationError,
  type Panel,
  ProbeFailure,
  type RequestInfo,
  type Work,
  extension,
  t,
} from "@open-conduit/sdk";

export const kind = "signoff.request";
export const requested = "signoff.requested";
export const decidedType = "signoff.decided";
export const choices = ["approve", "reject"];

/** A Work's sign-off, as the route opened it. */
export interface Signoff {
  subject: string;
  approvers: string[];
  requested_by: string;
}

/** Who decided a sign-off, how and when, from its signoff.decided Event. */
export interface Decision {
  choice: string;
  by: string;
  at: string;
}

/**
 * How the package misbehaves, for the negative controls only
 * (fixtures.ts): lenient lets anyone decide, stray shows a button for an
 * action it doesn't offer, and loose names an action on a request it
 * doesn't offer.
 */
export interface Modes {
  lenient?: boolean;
  stray?: boolean;
  loose?: boolean;
  command?: string[];
}

/** An approver as kind:id. */
const approverName = /^([a-z_]+):([^\s:]+)$/;

const caller = (c: { kind: string; id: string }) => `${c.kind}:${c.id}`;

/** The sign-off a target's Work carries, or undefined when it isn't one. */
function signoffOf(t: ActionTarget): Signoff | undefined {
  const w = t.work;
  if (w?.kind !== kind) return undefined;
  const d = w.context.data as Partial<Signoff> | undefined;
  if (typeof d?.subject !== "string" || !Array.isArray(d.approvers))
    return undefined;
  return {
    subject: d.subject,
    approvers: d.approvers.filter((a) => typeof a === "string"),
    requested_by: typeof d.requested_by === "string" ? d.requested_by : "",
  };
}

/** The Work's decision: the first signoff.decided Event delivered to it. */
async function decisionOf(
  work: Work,
  ctx: Context,
): Promise<Decision | undefined> {
  for (const e of await ctx.host.workEvents(work.id, 0, 0, ctx.signal)) {
    if (e.event.type !== decidedType) continue;
    const d = e.event.data?.data as Partial<Decision> | undefined;
    if (typeof d?.choice !== "string" || typeof d.by !== "string") continue;
    return {
      choice: d.choice,
      by: d.by,
      at: e.event.received_at ?? e.event.occurred_at ?? "",
    };
  }
  return undefined;
}

export function build(o: Modes = {}): Extension {
  /** Each scope's approvers, from the last configure. */
  let approvers = new Map<string, string[]>();

  const list = async (target: ActionTarget, ctx: Context) => {
    if (target.work === undefined) {
      if (!approvers.has(target.scope.id)) return [];
      return [
        {
          id: "request",
          label: "Ask for sign-off",
          prompt: "What needs signing off?",
        },
      ];
    }
    const s = signoffOf(target);
    if (s === undefined || (await decisionOf(target.work, ctx))) return [];
    return [
      {
        id: "decide",
        label: "Decide",
        prompt: s.subject,
        choices,
        awaited: true,
      },
    ];
  };

  const act = async (c: ActionCall, ctx: Context): Promise<ActionPlan> => {
    const by = caller(c.caller);
    const offered = (await list(c.target, ctx)).some((a) => a.id === c.action);
    if (c.action === "request") {
      if (!offered)
        throw new OperationError(
          "not_configured",
          "this scope has no signoff entry",
        );
      const subject = c.input.trim();
      if (subject === "" || subject.length > 200 || /[\n\t]/.test(subject))
        throw new OperationError(
          "bad_subject",
          "say what needs signing off, in one line of at most 200 characters",
        );
      // The same request plans the same Event, so a replay is one sign-off.
      const id = createHash("sha256")
        .update(`${c.target.scope.id}\n${by}\n${subject}`)
        .digest("hex")
        .slice(0, 16);
      return {
        event: {
          type: requested,
          correlation_key: { source: "signoff", external_id: id },
          data: {
            schema: "signoff.request.v1",
            data: {
              subject,
              approvers: approvers.get(c.target.scope.id) ?? [],
              requested_by: by,
            } satisfies Signoff,
          },
        },
        message: "Sign-off requested.",
      };
    }
    if (c.action !== "decide")
      throw new OperationError("unknown_action", `no action ${c.action}`);
    const s = signoffOf(c.target);
    if (s === undefined || !offered)
      throw new OperationError("not_open", "there is nothing to decide here");
    if (!o.lenient && !s.approvers.includes(by))
      throw new OperationError(
        "not_an_approver",
        "only this sign-off's approvers can decide it",
      );
    if (!choices.includes(c.input))
      throw new OperationError("bad_choice", "approve or reject");
    const key = c.target.work!.correlation_keys?.[0];
    return {
      event: {
        type: decidedType,
        ...(key ? { correlation_key: key } : {}),
        data: {
          schema: "signoff.decision.v1",
          data: { work: c.target.work!.id, choice: c.input, by },
        },
      },
      message: c.input === "approve" ? "Approved." : "Rejected.",
    };
  };

  const requests = async (
    target: ActionTarget,
    ctx: Context,
  ): Promise<RequestInfo[]> => {
    const s = signoffOf(target);
    if (s === undefined) return [];
    const base = { id: target.work!.id, label: s.subject };
    const d = await decisionOf(target.work!, ctx);
    if (d !== undefined)
      return [
        {
          ...base,
          state: "answered",
          by: d.by,
          ...(d.at ? { settledAt: new Date(d.at) } : {}),
        },
      ];
    return [
      {
        ...base,
        state: "open",
        action: o.loose ? "nudge" : "decide",
        responders: s.approvers,
        wording: {
          wants: s.subject,
          fields: [{ name: "Asked by", value: s.requested_by || "unknown" }],
          ...(o.loose
            ? {}
            : {
                choices: [
                  { choice: "approve", label: "Approve", tone: "affirm" },
                  {
                    choice: "reject",
                    label: "Reject",
                    tone: "danger",
                    confirm: "Reject this sign-off?",
                  },
                ],
              }),
        },
      },
    ];
  };

  const panels = async (
    target: ActionTarget,
    ctx: Context,
  ): Promise<Panel[]> => {
    const s = signoffOf(target);
    if (s === undefined) return [];
    const d = await decisionOf(target.work!, ctx);
    const decision = d
      ? `${d.choice === "approve" ? "Approved" : "Rejected"} by ${d.by}`
      : "Waiting for an approver";
    return [
      {
        id: "signoff",
        title: "Sign-off",
        sections: [
          {
            title: s.subject,
            fields: [
              { name: "Asked by", value: s.requested_by || "unknown" },
              { name: "Approvers", value: s.approvers.join(", ") || "none" },
              { name: "Decision", value: decision },
            ],
          },
          ...(d
            ? []
            : [{ actions: [o.stray ? "escalate" : "decide"] as string[] }]),
        ],
      },
    ];
  };

  return extension("signoff", {
    version: "0.1.0",
    title: "Sign-off",
    summary: "Ask a scope's approvers to approve or reject something.",
    ...(o.command ? { command: o.command } : {}),
  })
    .entryType("signoff", {
      config: t.object({
        approvers: t.array(t.string(), {
          description: "Who may decide, each as kind:id (operator:local).",
        }),
      }),
      validate: ({ approvers }) => {
        if (approvers.length === 0)
          throw new ConfigError("/approvers", "required", "name an approver");
        for (const [i, a] of approvers.entries())
          if (!approverName.test(a))
            throw new ConfigError(
              `/approvers/${i}`,
              "invalid",
              "an approver is kind:id",
            );
      },
      configure: (entries) => {
        const next = new Map<string, string[]>();
        for (const e of entries)
          next.set(e.scopeId, [
            ...(next.get(e.scopeId) ?? []),
            ...e.config.approvers,
          ]);
        approvers = next;
      },
    })
    .family(
      {
        type: requested,
        re_derivable: false,
        loss: "a lost request is asked again",
      },
      {
        type: decidedType,
        re_derivable: false,
        loss: "a lost decision is made again: the sign-off shows as waiting",
      },
    )
    .schema("signoff.request", 1)
    .schema("signoff.decision", 1)
    .workKind(kind)
    .route("signoff", {
      match: ({ event, work }) => {
        const e = event.event;
        if (e.type === decidedType)
          return work
            ? { match: true, reason: "decided" }
            : { match: false, reason: "no such sign-off" };
        if (e.type !== requested || e.correlation_key === undefined)
          return { match: false };
        if (work) return { match: true, reason: "already requested" };
        const s = e.data?.data as Signoff;
        return {
          match: true,
          create_id: e.correlation_key.external_id,
          kind,
          attach_keys: [e.correlation_key],
          display: { title: s.subject, requester: s.requested_by },
          context: { schema: "signoff.request.v1", data: s },
          reason: "requested",
        };
      },
    })
    .actions({ list, act, requests, panels })
    .annotate(async (work, ctx) => {
      if (work.kind !== kind) return [];
      const d = await decisionOf(work, ctx);
      return [
        {
          name: "Sign-off",
          value: d ? `${d.choice} by ${d.by}` : "waiting",
        },
      ];
    })
    .page("signoff", {
      title: "Sign-off",
      summary: "Ask for a sign-off and decide it.",
      entry: "signoff",
      workKind: kind,
      start: "request",
      compose: ["decide"],
      route: "signoff",
    })
    .probe("approver", {
      summary:
        "How an approver name reads: its kind and ID, or why it isn't one.",
      args: [
        {
          name: "name",
          summary: "The approver as the signoff entry would name it (kind:id).",
          required: true,
        },
      ],
      run: ({ name = "" }) => {
        const m = approverName.exec(name);
        if (m === null)
          throw new ProbeFailure(
            "an approver is kind:id, such as operator:local or slack_user:U123",
          );
        return { output: { kind: m[1], id: m[2] } };
      },
    });
}
