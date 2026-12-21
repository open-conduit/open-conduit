// The action, panel and request contracts, as conformance.CheckActions,
// CheckPanels and CheckRequests hold a Go provider to them. Each takes a
// TestActionProvider, which TestHost.actionProvider gives as the host
// reaches the extension over the wire, and throws why it fails.

import { OperationError } from "./errors.ts";
import {
  type ActionCaller,
  type ActionPlan,
  type Panel,
  PanelLimits,
  type RequestInfo,
  RequestState,
  Tone,
  panelProblem,
} from "./actions.ts";
import type { Action, ActionTarget, Scope, Work } from "./wire.ts";
import { testStart } from "./testing.ts";

/** An extension's actions, requests and panels as the host reaches them. */
export interface TestActionProvider {
  actions(target: ActionTarget): Promise<Action[]>;
  /** One invocation's plan, or the OperationError it was refused with. */
  invoke(call: {
    target: ActionTarget;
    action: string;
    input?: string;
    opening?: string;
    caller: ActionCaller;
  }): Promise<ActionPlan>;
  requests(target: ActionTarget): Promise<RequestInfo[]>;
  panels(target: ActionTarget): Promise<Panel[]>;
}

/** A scope as the host sends it in a target (state.scope's shape), for tests. */
export function testScope(id: string, o: Partial<Scope> = {}): Scope {
  return {
    id,
    name: id,
    config: {},
    revision: 1,
    created_at: testStart,
    updated_at: testStart,
    ...o,
  };
}

/** A Work as the host sends it, for tests: of kind in scope, its context data data. */
export function testWork(
  id: string,
  o: Partial<Work> & { data?: unknown } = {},
): Work {
  const { data, ...rest } = o;
  return {
    id,
    kind: "sdktest.work",
    scope_id: "s1",
    state: "waiting",
    correlation_keys: null,
    context: { schema: "sdktest.work.v1", data: data ?? {} },
    revision: 1,
    created_at: testStart,
    updated_at: testStart,
    ...rest,
  };
}

/**
 * The action contract (conformance.ActionFixture): action is offered on
 * available and not on unavailable; caller may invoke it, stranger may
 * not; input is valid and badInput, when set, refused; eventType is the
 * family a granted invocation produces.
 */
export interface ActionFixture {
  provider: TestActionProvider;
  available: ActionTarget;
  unavailable: ActionTarget;
  action: string;
  input: string;
  badInput?: string;
  caller: ActionCaller;
  stranger: ActionCaller;
  eventType: string;
}

const actionId = /^[a-z][a-z0-9_]*$/;

/**
 * Checks, as conformance.CheckActions does: listing is well formed and
 * offers the action only where it is available; a granted invocation plans
 * one Event of the expected family, the same each time, so a replay is
 * safe; and an unavailable target, a caller it doesn't recognise, invalid
 * input and an unknown action are each refused with an OperationError of
 * an authored code, so the host accepts no Event.
 */
export async function checkActions(f: ActionFixture): Promise<void> {
  const listed = async (t: ActionTarget) => {
    const seen = new Set<string>();
    for (const a of await f.provider.actions(t)) {
      if (!actionId.test(a.id) || a.label.trim() === "")
        throw new Error(`malformed action ${JSON.stringify(a)}`);
      if (seen.has(a.id)) throw new Error(`duplicate action ${a.id}`);
      seen.add(a.id);
    }
    return seen.has(f.action);
  };
  if (!(await listed(f.available)))
    throw new Error("action not offered where available");
  if (await listed(f.unavailable))
    throw new Error("action offered where nothing is outstanding");
  const call = {
    target: f.available,
    action: f.action,
    input: f.input,
    caller: f.caller,
  };
  let plan: ActionPlan;
  try {
    plan = await f.provider.invoke(call);
  } catch (err) {
    throw new Error(`granted invocation failed: ${String(err)}`);
  }
  if (plan.event.type !== f.eventType || plan.event.type.startsWith("core."))
    throw new Error(`plan event type ${plan.event.type}, want ${f.eventType}`);
  const again = await f.provider.invoke(call);
  if (JSON.stringify(again) !== JSON.stringify(plan))
    throw new Error("invocation is not deterministic");
  const refused = async (what: string, c: typeof call) => {
    try {
      await f.provider.invoke(c);
    } catch (err) {
      if (
        err instanceof OperationError &&
        actionId.test(err.code) &&
        err.message.trim() !== ""
      )
        return;
      throw new Error(`${what} not refused with an authored code: ${err}`);
    }
    throw new Error(`${what} not refused`);
  };
  await refused("unavailable target", { ...call, target: f.unavailable });
  await refused("unrecognised caller", { ...call, caller: f.stranger });
  if (f.badInput !== undefined)
    await refused("invalid input", { ...call, input: f.badInput });
  await refused("unknown action", { ...call, action: "no_such_action" });
}

/** The panel contract (conformance.PanelFixture): panels show on shown and not on hidden. */
export interface PanelFixture {
  provider: TestActionProvider;
  shown: ActionTarget;
  hidden: ActionTarget;
}

/**
 * Checks, as conformance.CheckPanels does: on shown, 1 to PanelLimits.panels
 * panels, each within the document limits (panelProblem) with a unique
 * ID, every button naming an action listed on the same target, the same
 * panels each time; and none on hidden.
 */
export async function checkPanels(f: PanelFixture): Promise<void> {
  const panels = await f.provider.panels(f.shown);
  if (panels.length === 0 || panels.length > PanelLimits.panels)
    throw new Error(
      `shows ${panels.length} panels, want 1 to ${PanelLimits.panels}`,
    );
  const listed = new Set((await f.provider.actions(f.shown)).map((a) => a.id));
  const seen = new Set<string>();
  for (const p of panels) {
    const bad = panelProblem(p);
    if (bad) throw new Error(`panel not shown: ${bad}`);
    if (seen.has(p.id)) throw new Error(`duplicate panel ${p.id}`);
    seen.add(p.id);
    for (const s of p.sections)
      for (const a of s.actions ?? [])
        if (!listed.has(a))
          throw new Error(
            `panel ${p.id} offers action ${a} the provider does not list here`,
          );
  }
  const again = await f.provider.panels(f.shown);
  if (JSON.stringify(again) !== JSON.stringify(panels))
    throw new Error("panels are not deterministic");
  const hidden = await f.provider.panels(f.hidden);
  if (hidden.length !== 0)
    throw new Error(
      `panels shown where there is nothing to show: ${hidden.length}`,
    );
}

/**
 * The request contract (conformance.RequestFixture): answerable has an
 * open request one of its offered actions answers now; others are more
 * targets the rules hold on (one settled, one with nothing outstanding).
 */
export interface RequestFixture {
  provider: TestActionProvider;
  answerable: ActionTarget;
  others: ActionTarget[];
}

const states = new Set<string>(Object.values(RequestState));

/**
 * Checks, as conformance.CheckRequests does, on every target: each request
 * has an ID unique on the target and a label, a known state, and who and
 * when only once settled; its wording is an approval or a question, not
 * both, each choice worded once, toned affirm, danger or not at all, and
 * one of its action's choices; its action is named only while it is open,
 * offered on the target now, and by no other request. answerable reports
 * an open request with its action.
 */
export async function checkRequests(f: RequestFixture): Promise<void> {
  const check = async (t: ActionTarget): Promise<number> => {
    const requests = await f.provider.requests(t);
    const choices = new Map(
      (await f.provider.actions(t)).map((a) => [a.id, a.choices ?? []]),
    );
    const ids = new Set<string>();
    const named = new Set<string>();
    let answerable = 0;
    for (const r of requests) {
      if (r.id.trim() === "" || r.label.trim() === "")
        throw new Error(`request without an ID or label: ${JSON.stringify(r)}`);
      if (ids.has(r.id)) throw new Error(`request ID ${r.id} reported twice`);
      if (!states.has(r.state))
        throw new Error(`request ${r.id} has state ${r.state}`);
      if (r.by && r.state === RequestState.Open)
        throw new Error(`open request ${r.id} says who settled it`);
      if (r.settledAt !== undefined && r.state === RequestState.Open)
        throw new Error(`open request ${r.id} says when it was settled`);
      const w = r.wording;
      if (w !== undefined) {
        if (w.wants && w.question)
          throw new Error(
            `request ${r.id} is worded as an approval and a question`,
          );
        const worded = new Set<string>();
        for (const c of w.choices ?? []) {
          if (worded.has(c.choice))
            throw new Error(`request ${r.id} words choice ${c.choice} twice`);
          if (c.tone && c.tone !== Tone.Affirm && c.tone !== Tone.Danger)
            throw new Error(
              `request ${r.id} gives choice ${c.choice} the tone ${c.tone}`,
            );
          if (r.action && !(choices.get(r.action) ?? []).includes(c.choice))
            throw new Error(
              `request ${r.id} words choice ${c.choice}, which action ${r.action} doesn't offer`,
            );
          worded.add(c.choice);
        }
      }
      ids.add(r.id);
      if (!r.action) continue;
      if (r.state !== RequestState.Open)
        throw new Error(`settled request ${r.id} names action ${r.action}`);
      if (!choices.has(r.action))
        throw new Error(
          `request ${r.id} names action ${r.action}, which is not offered`,
        );
      if (named.has(r.action))
        throw new Error(`action ${r.action} is named by two requests`);
      named.add(r.action);
      answerable++;
    }
    return answerable;
  };
  if ((await check(f.answerable)) === 0)
    throw new Error("no open request with its action where one is answerable");
  for (const t of f.others) await check(t);
}
