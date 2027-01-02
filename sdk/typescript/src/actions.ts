// Actions, requests, panels, annotations and pages: what an extension
// shows and offers a person on the scope and Work pages of every operator
// view, as protocol/sdk serves sdk.Extension's Actions, Act, Requests,
// Panels and Annotate.
//
// An action is offered on a target (a scope, or a Work in it) while list
// names it, and invoking it is act's decision: it authorises one call by
// returning the one Event the host accepts under core.action, or refuses
// with an OperationError, whose code and message reach the caller. A panel
// is a constrained document core renders, so no extension code runs in
// the browser; its buttons name actions, which the host shows only while
// list offers them on the same target and invokes through the action
// path, so a panel confers no authority of its own. list, requests and
// panels are called on every view refresh and must not write state.

import { Code, ProtocolError } from "./errors.ts";
import type { Context } from "./extension.ts";
import type {
  Action,
  ActionTarget,
  Annotation,
  Caller,
  Event,
  PageDecl,
  Panel as WirePanel,
  Request as WireRequest,
  Wording,
  Work,
  WorkActParams,
} from "./wire.ts";

export type { Action, ActionTarget, Annotation, Wording };

/** Who invokes an action, as kind and ID (extension.Caller). */
export type ActionCaller = Caller;

/** The operator at this host's own terminal or web view (extension.LocalOperator). */
export const LocalOperator: ActionCaller = { kind: "operator", id: "local" };

/** One invocation of an action. input is what the person gave: a choice, text, or a secret's name. opening is the opening message, given only to an action whose opening asks for one, and never empty. */
export interface ActionCall {
  target: ActionTarget;
  action: string;
  input: string;
  opening?: string;
  caller: ActionCaller;
}

/**
 * An authorised invocation: the one Event the host accepts under
 * core.action, of a family the extension declares. It carries only a type,
 * a correlation key (in the extension's own source namespace) and data;
 * the host assigns the rest. message, when set, is shown to the caller.
 */
export interface ActionPlan {
  event: Pick<Event, "type" | "correlation_key" | "data">;
  message?: string;
}

/** The states of a request (extension.Request*). */
export const RequestState = {
  Open: "open",
  Answered: "answered",
  Refused: "refused",
  Expired: "expired",
  Withdrawn: "withdrawn",
} as const;
export type RequestState = (typeof RequestState)[keyof typeof RequestState];

/** The tones a worded choice may take (extension.Tone*). */
export const Tone = { Affirm: "affirm", Danger: "danger" } as const;

/**
 * One request a person is asked to decide (extension.Request): open until
 * it is answered, refused, expires or is withdrawn. An open one names the
 * action that answers it (offered on the same target now), and only a
 * settled one says who settled it and when.
 */
export interface RequestInfo {
  id: string;
  label: string;
  detail?: string;
  action?: string;
  responders?: string[];
  state: RequestState;
  by?: string;
  settledAt?: Date;
  wording?: Wording;
}

/**
 * One line of a panel's conversation; at is when it was said. by is the person
 * who wrote it, or did what the note says: the actor of the Event behind it.
 * The host shows that person "You" and everyone else their name, so text never
 * says "you".
 */
export interface PanelMessage {
  from: "operator" | "participant" | "note";
  by?: string;
  label?: string;
  text: string;
  at?: Date;
  choices?: string[];
  chosen?: string;
}

/** A panel section as a handler writes it: the wire's, with Dates for times. */
export type PanelSection = Omit<WirePanel["sections"][number], "messages"> & {
  messages?: PanelMessage[];
};

/** One panel on a target (extension.Panel). */
export interface Panel {
  id: string;
  title: string;
  sections: PanelSection[];
}

export interface ActionsSpec {
  /** The actions available on the target now; none where nothing is outstanding. */
  list?: (target: ActionTarget, ctx: Context) => Action[] | Promise<Action[]>;
  /** Authorises one invocation, or throws OperationError to refuse it. */
  act?: (call: ActionCall, ctx: Context) => ActionPlan | Promise<ActionPlan>;
  /** The requests the actions answer on the target, open and settled. */
  requests?: (
    target: ActionTarget,
    ctx: Context,
  ) => RequestInfo[] | Promise<RequestInfo[]>;
  /** The panels to show on the target now; none where there is nothing to say. */
  panels?: (target: ActionTarget, ctx: Context) => Panel[] | Promise<Panel[]>;
  /**
   * Some actions ask a person for a secret (Action.secret), which the host
   * takes privately and passes to act by name. Without it, a listing that
   * offers one is refused, as the host refuses it.
   */
  secretActions?: boolean;
  /**
   * On a scope the extension goes by the name of the first of its entries
   * there rather than its own, as an action's delivery and an annotation's
   * source. It needs an entry type.
   */
  entryNamed?: boolean;
}

/** @internal The served form of an ActionsSpec. */
export interface ActionsHandler {
  list?: (p: ActionTarget, ctx: Context) => Promise<unknown>;
  act?: (p: WorkActParams, ctx: Context) => Promise<unknown>;
  requests?: (p: ActionTarget, ctx: Context) => Promise<unknown>;
  panels?: (p: ActionTarget, ctx: Context) => Promise<unknown>;
}

/** @internal */
export function actionsHandler(spec: ActionsSpec): ActionsHandler {
  const out: ActionsHandler = {};
  const { list, act, requests, panels } = spec;
  if (list !== undefined)
    out.list = async (target, ctx) => {
      const actions = await list(target, ctx);
      for (const a of actions)
        if (a.secret && !spec.secretActions)
          throw new ProtocolError(
            Code.Internal,
            `action ${a.id} asks for a secret, but the extension doesn't declare secretActions`,
          );
      return actions.length > 0 ? { actions: actions.map(action) } : {};
    };
  if (act !== undefined)
    out.act = async (p, ctx) => {
      const plan = await act(
        {
          target: p.target,
          action: p.action,
          input: p.input ?? "",
          ...(p.opening ? { opening: p.opening } : {}),
          caller: p.caller,
        },
        ctx,
      );
      const e = plan.event;
      // Only what a plan may carry crosses: the host assigns the rest.
      return {
        event: {
          type: e.type,
          ...(e.correlation_key ? { correlation_key: e.correlation_key } : {}),
          ...(e.data === undefined ? {} : { data: e.data }),
        },
        ...(plan.message ? { message: plan.message } : {}),
      };
    };
  if (requests !== undefined)
    out.requests = async (target, ctx) => {
      const rs = await requests(target, ctx);
      return rs.length > 0 ? { requests: rs.map(wireRequest) } : {};
    };
  if (panels !== undefined)
    out.panels = async (target, ctx) => {
      const ps = await panels(target, ctx);
      return ps.length > 0 ? { panels: ps.map(wirePanel) } : {};
    };
  return out;
}

function action(a: Action): Action {
  return {
    id: a.id,
    label: a.label,
    ...(a.prompt ? { prompt: a.prompt } : {}),
    ...(a.choices?.length ? { choices: [...a.choices] } : {}),
    ...(a.pattern ? { pattern: a.pattern } : {}),
    ...(a.detail ? { detail: a.detail } : {}),
    ...(a.awaited ? { awaited: true } : {}),
    ...(a.secret ? { secret: a.secret } : {}),
    ...(a.opening ? { opening: a.opening } : {}),
  };
}

function time(d: Date | undefined, what: string): string | undefined {
  if (d === undefined) return undefined;
  if (!(d instanceof Date) || Number.isNaN(d.getTime()))
    throw new ProtocolError(Code.Internal, `${what} is not a valid Date`);
  return d.toISOString();
}

function wireRequest(r: RequestInfo): WireRequest {
  const settled = time(r.settledAt, `request ${r.id}'s settledAt`);
  return {
    id: r.id,
    label: r.label,
    ...(r.detail ? { detail: r.detail } : {}),
    ...(r.action ? { action: r.action } : {}),
    ...(r.responders?.length ? { responders: [...r.responders] } : {}),
    state: r.state,
    ...(r.by ? { by: r.by } : {}),
    ...(settled ? { settled_at: settled } : {}),
    ...(r.wording ? { wording: r.wording } : {}),
  };
}

function wirePanel(p: Panel): WirePanel {
  return {
    id: p.id,
    title: p.title,
    sections: p.sections.map((s) => {
      const { messages, ...rest } = s;
      if (messages === undefined) return rest;
      return {
        ...rest,
        messages: messages.map((m) => {
          const { at, ...line } = m;
          const when = time(at, `panel ${p.id}'s message time`);
          return when ? { ...line, at: when } : line;
        }),
      };
    }),
  };
}

/** Panel limits (extension.MaxPanel*): a panel over them is not shown. */
export const PanelLimits = {
  panels: 4,
  sections: 16,
  fields: 32,
  links: 16,
  columns: 8,
  rows: 100,
  title: 200,
  value: 2048,
  text: 8192,
  messages: 200,
  choices: 16,
  person: 320,
} as const;

const panelId = /^[a-z][a-z0-9_]{0,63}$/;
const bytes = (s: string) => Buffer.byteLength(s, "utf8");

/** text checks one string of a panel or page (extension's text and line). */
function text(
  what: string,
  s: string | undefined,
  limit: number,
  required: boolean,
  oneLine = false,
): string | undefined {
  const v = s ?? "";
  if (required && v.trim() === "") return `${what} is required`;
  if (bytes(v) > limit) return `${what} is longer than ${limit} bytes`;
  for (const ch of v) {
    const c = ch.codePointAt(0)!;
    if (c >= 0xd800 && c <= 0xdfff) return `${what} is not UTF-8`;
    if (oneLine && (c === 0x0a || c === 0x09)) return `${what} is not one line`;
    if ((c < 0x20 && c !== 0x0a && c !== 0x09) || c === 0x7f)
      return `${what} has a control character`;
  }
  return undefined;
}

function httpURL(s: string): boolean {
  if (bytes(s) > PanelLimits.value) return false;
  try {
    const u = new URL(s);
    return (u.protocol === "http:" || u.protocol === "https:") && u.host !== "";
  } catch {
    return false;
  }
}

/**
 * Why a panel can't be shown, or undefined (extension.Panel.Validate): the
 * host shows no panel over its limits, and never truncates one into
 * something the extension didn't say.
 */
export function panelProblem(p: Panel): string | undefined {
  if (!panelId.test(p.id)) return `panel id "${p.id}" is not [a-z][a-z0-9_]*`;
  const title = text("title", p.title, PanelLimits.title, true);
  if (title) return title;
  if (p.sections.length === 0 || p.sections.length > PanelLimits.sections)
    return `panel ${p.id} has ${p.sections.length} sections, want 1 to ${PanelLimits.sections}`;
  for (const [i, s] of p.sections.entries()) {
    const bad = sectionProblem(s);
    if (bad) return `panel ${p.id} section ${i + 1}: ${bad}`;
  }
  return undefined;
}

function sectionProblem(s: PanelSection): string | undefined {
  if (
    !s.title &&
    !s.text &&
    !s.fields?.length &&
    s.table === undefined &&
    !s.messages?.length &&
    !s.links?.length &&
    !s.actions?.length
  )
    return "empty section";
  const checks: (string | undefined)[] = [
    text("title", s.title, PanelLimits.title, false),
    text("text", s.text, PanelLimits.text, false),
  ];
  const fields = s.fields ?? [];
  if (fields.length > PanelLimits.fields)
    return `more than ${PanelLimits.fields} fields`;
  for (const f of fields)
    checks.push(
      text("field name", f.name, PanelLimits.title, true),
      text("field value", f.value, PanelLimits.value, false),
    );
  const table = s.table;
  if (table !== undefined) {
    const rows = table.rows ?? [];
    if (
      table.columns.length === 0 ||
      table.columns.length > PanelLimits.columns ||
      rows.length > PanelLimits.rows
    )
      return `table must have 1 to ${PanelLimits.columns} columns and at most ${PanelLimits.rows} rows`;
    for (const c of table.columns)
      checks.push(text("column", c, PanelLimits.title, false));
    for (const r of rows) {
      if (r.length !== table.columns.length)
        return `table row has ${r.length} cells for ${table.columns.length} columns`;
      for (const c of r) checks.push(text("cell", c, PanelLimits.value, false));
    }
  }
  const messages = s.messages ?? [];
  if (messages.length > PanelLimits.messages)
    return `more than ${PanelLimits.messages} messages`;
  for (const m of messages) {
    if (!["operator", "participant", "agent", "note"].includes(m.from))
      return `message from "${m.from}" is not operator, participant or note`;
    checks.push(
      text("message by", m.by, PanelLimits.person, false, true),
      text("message label", m.label, PanelLimits.title, false, true),
      text("message", m.text, PanelLimits.text, true),
    );
    if ((m.choices?.length ?? 0) > PanelLimits.choices)
      return `message has more than ${PanelLimits.choices} choices`;
    for (const c of m.choices ?? [])
      checks.push(text("choice", c, PanelLimits.title, true, true));
    checks.push(text("chosen", m.chosen, PanelLimits.title, false, true));
  }
  const links = s.links ?? [];
  if (links.length > PanelLimits.links)
    return `more than ${PanelLimits.links} links`;
  for (const l of links) {
    checks.push(text("link label", l.label, PanelLimits.title, true));
    if (!httpURL(l.url)) return `link "${l.url}" is not an http or https URL`;
  }
  const seen = new Set<string>();
  for (const a of s.actions ?? []) {
    if (!panelId.test(a) || seen.has(a))
      return `action "${a}" is not an action id, or repeats`;
    seen.add(a);
  }
  return checks.find((c) => c !== undefined);
}

/** A page the extension contributes to the operator's web view (extension.Page). */
export interface PageSpec {
  /** One line, at most 60 bytes. */
  title: string;
  summary?: string;
  /** The extension entry type whose scopes offer the page; its entry provides every action named here. */
  entry: string;
  /** The kind of the Work a session is. */
  workKind: string;
  /** The action on the scope that starts a session. */
  start: string;
  /** The actions on the session the message box sends, the first offered winning. */
  compose?: string[];
  /** The route handler whose binding's grants the operator may turn on when starting. */
  route?: string;
}

const pageId = /^[a-z][a-z0-9_-]{0,31}$/;

/** The page's declaration, or throws why it can't be offered (extension.Page.Validate). */
export function pageDecl(id: string, p: PageSpec): PageDecl {
  const refuse = (why: string): never => {
    throw new Error(`sdk: page ${id}: ${why}`);
  };
  if (!pageId.test(id)) refuse(`page id "${id}" is not [a-z][a-z0-9_-]*`);
  const bad =
    text("page title", p.title, 60, true, true) ??
    text("page summary", p.summary, 400, false);
  if (bad) refuse(bad);
  if (!p.entry || !p.workKind) refuse("it needs an entry type and a work kind");
  if (!panelId.test(p.start)) refuse(`start "${p.start}" is not an action id`);
  if ((p.compose?.length ?? 0) > 4) refuse("more than 4 compose actions");
  for (const a of p.compose ?? [])
    if (!panelId.test(a)) refuse(`compose "${a}" is not an action id`);
  return {
    id,
    title: p.title,
    ...(p.summary ? { summary: p.summary } : {}),
    entry: p.entry,
    work_kind: p.workKind,
    start: p.start,
    ...(p.compose?.length ? { compose: [...p.compose] } : {}),
    ...(p.route ? { route: p.route } : {}),
  };
}

/** Annotates a Work: name/value lines shown on its view (manifest annotate). */
export type AnnotateFn = (
  work: Work,
  ctx: Context,
) => Annotation[] | Promise<Annotation[]>;
