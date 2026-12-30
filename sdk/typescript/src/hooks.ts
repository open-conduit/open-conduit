// Calendar recurrences (recurrence.next), dependency filters
// (dependency.filter), operation and start gates (operation.gate,
// work.admit), wait target resolvers (target.resolve), segment ends
// (segment.ended) and event rendering (event.render), as protocol/sdk
// serves sdk.Extension's Recurrences, Filter, Gate, Start,
// TargetResolvers, SegmentEnded and Render (protocol/sdk/sdk.go).
//
// recurrence.next and dependency.filter run inside one of the host's
// transactions, so their functions are synchronous and get no host: the
// protocol forbids calling the host back from them, and the host refuses a
// call that does (reentrant_call). They must be pure and deterministic, as
// the host may ask again when its transaction runs again.

import type { Context } from "./extension.ts";
import type {
  Authority,
  Dependency,
  Event,
  Key,
  Payload,
  Timer,
  WaitRequest,
  Work,
} from "./wire.ts";

/** One firing of a recurring timer, for its kind's recurrence to answer. */
export interface RecurrenceCall {
  /** The spec timer.arm gave, any JSON value. */
  spec: unknown;
  /** The timer that fired. */
  fired: Timer;
  /** The host's now, RFC 3339. */
  now: string;
}

/**
 * A recurrence's answer: the Event this firing yields (of the extension's
 * own families, sourced in its namespace), if any, and the timer that
 * fires next, if any. Neither ends the recurrence.
 */
export interface RecurrenceNext {
  occurrence?: Event;
  next?: Timer;
}

/**
 * A calendar recurrence kind (sdk.RecurrenceFunc). It runs inside the
 * timer's fire-and-rearm transaction: synchronous, with no host, pure and
 * deterministic. What it throws aborts the transaction, and the timer stays
 * due and is fired again.
 */
export type RecurrenceFn = (c: RecurrenceCall) => RecurrenceNext | undefined;

/**
 * Whether an Event on a wait's dependency matches the filter the wait
 * operation put on it (sdk.Extension.Filter). It runs inside the host's
 * transaction: synchronous, with no host, pure and deterministic. What it
 * throws is reported as the filter failing about that Event, which the
 * host asks about again within a bound.
 */
export type DependencyFilterFn = (filter: Payload, event: Event) => boolean;

/** A call to another extension's operation, about to be served (extension.GateCall). */
export interface GateCall {
  operation: string;
  /** The extension that owns the operation. */
  owner: string;
  /** The caller's authority. */
  authority: Authority;
  input: Payload;
  /** The capability a client made the call for for the agent; "" for the agent's own call. */
  capability: string;
  /** The operation's sentence for a person, "" when it declares none. */
  wants: string;
}

/** What a gate parks the caller on instead of letting the call through: a wait, as a wait operation's. */
export interface GateWait {
  wait: WaitRequest;
  dependencies?: Dependency[];
  /** What the caller is told, as a payload of one of the extension's schemas. */
  output: Payload;
}

/**
 * The extension's gate on other extensions' operations (extension.Gate):
 * undefined lets the call through, a GateWait parks the caller instead, and
 * an OperationError refuses it, reaching the caller verbatim. The host asks
 * only about calls in the extension's scopes, and fails closed: anything
 * else thrown, or no answer in time, refuses the call.
 */
export type OperationGateFn = (
  call: GateCall,
  ctx: Context,
) => GateWait | undefined | Promise<GateWait | undefined>;

/** A Work whose first attempt is about to start (extension.StartCall). */
export interface StartCall {
  work: Work;
  /** The binding it would run on. */
  binding: string;
  /** The Event that would be its first input. */
  event: Event;
}

/**
 * The extension's start gate (extension.StartGate): undefined lets the
 * start through, a hold holds the Work until host.settleHold admits or
 * cancels it. What it throws means it could not decide, and the start is
 * refused for now. The host asks only about Work in the extension's scopes.
 */
export type StartGateFn = (
  call: StartCall,
  ctx: Context,
) => { reason?: string } | undefined | Promise<{ reason?: string } | undefined>;

/** The correlation key and Event types that end a wait target (all of the extension's own families). */
export interface ResolvedTarget {
  key: Key;
  types: string[];
}

/**
 * Resolves a named wait target of one kind in a scope ("job" for a
 * `job:<name>` condition): undefined when the extension has no such target
 * there. The host asks only in the extension's scopes, and claims nothing
 * if any type isn't one of its families.
 */
export type TargetFn = (
  target: { scopeId: string; name: string },
  ctx: Context,
) => ResolvedTarget | undefined | Promise<ResolvedTarget | undefined>;

/**
 * Told an execution's container segment ended, so the extension revokes
 * what it issued for it. It is best effort: the host doesn't wait for it,
 * and the extension sweeps what it misses itself.
 */
export type SegmentEndFn = (
  executionId: string,
  ctx: Context,
) => void | Promise<void>;

/** Ended Work an operator had erased, as the host tells an extension of it. */
export interface ErasedWork {
  workId: string;
  scopeId: string;
  /** The Work's correlation keys, for a record that names one of those. */
  keys: Key[];
  /** The Work's attempts, for a record that names one of those. */
  executionIds: string[];
}

/**
 * Takes the words out of what the extension keeps of ended Work an operator
 * had erased: what people and agents wrote, and who they are. It may be told
 * of the same Work again, and of Work it keeps nothing of. When it throws,
 * the host tells it again later.
 *
 * It may return the keys, which no Work owns, of Events it accepted that are
 * about the Work: the host erases what those Events carry too.
 */
export type WorkErasedFn = (
  erased: ErasedWork,
  ctx: Context,
) => void | { eventsOn: Key[] } | Promise<void | { eventsOn: Key[] }>;

/**
 * Renders an Event of the extension's own families for an agent's prompt;
 * undefined leaves it to the host's generic rendering, as does a failure.
 */
export type RenderFn = (
  event: Event,
  ctx: Context,
) => string | undefined | Promise<string | undefined>;

/**
 * What an Event says to a person reading a Work's history: extension.EventDescription.
 * With a speaker, summary follows who did it ("replied in the thread").
 * text is what they wrote, as Markdown.
 */
export interface Description {
  speaker?: "person" | "work" | "other";
  author?: string;
  summary: string;
  text?: string;
  links?: { label: string; url: string }[];
  /**
   * How the Event leaves an item Work can own or open: word reads after its
   * name ("merged"), and over says nothing more is to be done with it.
   */
  item?: {
    key: { source: string; external_id: string };
    word?: string;
    over?: boolean;
  };
}

/**
 * Describes an Event of the extension's own families as part of work's
 * history; undefined leaves the host to show it by its type.
 */
export type DescribeFn = (
  event: Event,
  work: Work,
  ctx: Context,
) => Description | undefined | Promise<Description | undefined>;
