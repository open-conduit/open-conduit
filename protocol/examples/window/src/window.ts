// window: change windows, in TypeScript, through the in-transaction and
// routing hooks.
//
// A window entry names the UTC days and hour a change window opens, and
// for how many hours. While it is shut:
//
// - its operation gate parks calls to the operations it guards (guard)
//   until it opens, and its start gate holds Work that would start on the
//   bindings it guards (bindings); the window-release task admits the
//   held Work once the window is open (host.settleHold).
//
// Each window has a timer of the window.weekly recurrence, armed by the
// window-arm task: every time it fires, the recurrence answers the
// window.opened Event for that slot and the timer for the next. The
// recurrence runs inside the host's transaction, so it is pure: the slot
// and the spec decide everything.
//
// - window.wait parks the calling Work until a window opens, optionally
//   on given days only: a dependency on the window's key, aliased in as
//   window.reached, whose filter the dependency filter decides.
// - Another extension's wait names a window as `window:<name>`, which the
//   target resolver turns into the window's key and window.opened.
// - window.pass issues the calling execution a pass while the window is
//   open; when the execution's container segment ends, its passes are
//   revoked. window.status answers the scope's windows and the caller's
//   passes.
// - window.opened renders for an agent's prompt as a sentence.
//
// sloppy is the negative control: its occurrences claim another source,
// and its targets answer another extension's Event type. The host refuses
// both.

import {
  Code,
  ConfigError,
  type EntryOf,
  type Event,
  type GateWait,
  type Infer,
  OperationError,
  ProtocolError,
  type Timer,
  extension,
  t,
  text,
} from "@open-conduit/sdk";

const hourMs = 3600_000;
const dayMs = 24 * hourMs;

const WindowConfig = t.object({
  days: t.array(
    t.integer({
      description:
        "The UTC days the window opens on, 0 for Sunday to 6 for Saturday; none for a window that stays shut.",
    }),
  ),
  start: t.integer({ description: "The UTC hour it opens at, 0 to 23." }),
  hours: t.integer({ description: "How many hours it stays open, 1 to 24." }),
  guard: t.optional(
    t.array(
      t.string({
        description:
          "Operations of other extensions to park while the window is shut, such as github.pr.merge.",
      }),
    ),
  ),
  bindings: t.optional(
    t.array(
      t.string({
        description:
          "Bindings whose Work is held from starting while the window is shut.",
      }),
    ),
  ),
});
type WindowConfig = Infer<typeof WindowConfig>;

/** The recurrence's spec: everything a firing needs, as the timer keeps it. */
interface Spec {
  scope: string;
  name: string;
  days: number[];
  start: number;
  hours: number;
}

/** The KV namespace the extension keeps held Work and passes in. */
const ns = "window";

export interface Options {
  /** The negative control: occurrences from another source, targets of another extension's type. */
  sloppy?: boolean;
  /** The package's command (default ["window-extension"]). */
  command?: string[];
  /** The clock (default the system's); tests set the test host's. */
  now?: () => Date;
}

/** The slots of a window, its opening times, from a week before at to a week after. */
function slots(days: number[], start: number, at: number): number[] {
  const today = Math.floor(at / dayMs) * dayMs;
  const out: number[] = [];
  for (let k = -8; k <= 8; k++) {
    const day = today + k * dayMs;
    if (days.includes(new Date(day).getUTCDay()))
      out.push(day + start * hourMs);
  }
  return out;
}

/** The first slot strictly after at, or undefined for a window that never opens. */
export function nextSlot(
  days: number[],
  start: number,
  at: number,
): number | undefined {
  return slots(days, start, at).find((s) => s > at);
}

/** Whether the window is open at at: in a slot that began at or before it and hasn't ended. */
export function isOpen(c: WindowConfig, at: number): boolean {
  return slots(c.days, c.start, at).some(
    (s) => s <= at && at < s + c.hours * hourMs,
  );
}

const keyOf = (scope: string, name: string) => ({
  source: "window",
  external_id: `${scope}/${name}`,
});

/** The window.opened Event of one slot. */
function opened(spec: Spec, slot: string, source: string): Event {
  const id = `${spec.scope}/${spec.name}/${slot}`;
  return {
    id: `window/${id}`,
    type: "window.opened",
    source,
    delivery_id: `opened/${id}`,
    correlation_key: keyOf(spec.scope, spec.name),
    data: {
      schema: "window.opened.v1",
      data: { window: spec.name, at: slot, hours: spec.hours },
    },
  };
}

/** The window's timer for a slot. */
function timer(spec: Spec, slot: number): Timer {
  const at = new Date(slot).toISOString();
  return {
    id: `window/${spec.scope}/${spec.name}`,
    fire_at: at,
    event: opened(spec, at, "window"),
  };
}

function weekday(at: string): number {
  return new Date(at).getUTCDay();
}

export function build(o: Options = {}) {
  const now = () => (o.now ?? (() => new Date()))().getTime();
  // Every window entry, by scope and name; rebuilt on every configuration generation.
  let windows = new Map<string, Map<string, WindowConfig>>();
  const windowsOf = (scope: string) => windows.get(scope) ?? new Map();
  const find = (scope: string, name: string): WindowConfig => {
    const c = windowsOf(scope).get(name);
    if (c === undefined)
      throw new OperationError(
        "unknown_window",
        `this scope has no window named ${name}`,
      );
    return c;
  };
  /** The wait on a window's next opening, aliased into the waiting Work. */
  const until = (
    scope: string,
    name: string,
    filter: { days?: number[] } = {},
  ) => ({
    wait: {
      types: ["window.reached"],
      description: `Waiting for the ${name} change window to open`,
    },
    dependencies: [
      {
        id: `window/${name}`,
        source_key: keyOf(scope, name),
        types: ["window.opened"],
        alias_type: "window.reached",
        filter: filter.days?.length
          ? { schema: "window.filter.v1", data: { days: filter.days } }
          : {},
        label: `window:${name}`,
      },
    ],
  });

  return extension("window", {
    version: "0.1.0",
    summary:
      "Example TypeScript extension: change windows that park guarded operations and hold guarded starts while they are shut.",
    ...(o.command === undefined ? {} : { command: o.command }),
  })
    .family(
      {
        type: "window.opened",
        re_derivable: false,
        loss: "a missed opening is not opened again: Work waiting on it waits for the next one",
      },
      {
        type: "window.reached",
        re_derivable: false,
        loss: "a waiting Work misses the opening and waits for the next one",
      },
    )
    .schema("window.opened", 1)
    .schema("window.filter", 1)
    .schema("window.gated", 1)
    .entryType("window", {
      config: WindowConfig,
      validate: (c) => {
        if (c.days.some((d) => d < 0 || d > 6 || !Number.isInteger(d)))
          throw new ConfigError("days", "range", "days are 0 to 6");
        if (new Set(c.days).size !== c.days.length)
          throw new ConfigError("days", "duplicate", "a day is named twice");
        if (c.start < 0 || c.start > 23)
          throw new ConfigError("start", "range", "start is an hour, 0 to 23");
        if (c.hours < 1 || c.hours > 24)
          throw new ConfigError("hours", "range", "hours is 1 to 24");
      },
      configure: (entries: EntryOf<WindowConfig>[]) => {
        const next = new Map<string, Map<string, WindowConfig>>();
        for (const e of entries) {
          const scope = next.get(e.scopeId) ?? new Map();
          scope.set(e.name, e.config);
          next.set(e.scopeId, scope);
        }
        windows = next;
      },
    })
    .recurrence("window.weekly", ({ spec, fired, now: at }) => {
      const s = spec as Spec;
      const after = Math.max(Date.parse(fired.fire_at), Date.parse(at));
      const next = nextSlot(s.days, s.start, after);
      return {
        occurrence: opened(s, fired.fire_at, o.sloppy ? "elsewhere" : "window"),
        ...(next === undefined ? {} : { next: timer(s, next) }),
      };
    })
    .task("window-arm", 300, async ({ host }) => {
      // Arms each window's timer once. The timer keeps its spec, so a
      // changed entry takes effect when its timer is cancelled and armed
      // again (window-arm after the entry is removed and added back).
      for (const [scope, byName] of windows)
        for (const [name, c] of byName as Map<string, WindowConfig>) {
          const spec: Spec = {
            scope,
            name,
            days: c.days,
            start: c.start,
            hours: c.hours,
          };
          const slot = nextSlot(c.days, c.start, now());
          if (slot === undefined) continue;
          try {
            await host.armTimer(scope, timer(spec, slot), {
              kind: "window.weekly",
              spec,
            });
          } catch (err) {
            // Already armed.
            if (!(err instanceof ProtocolError && err.code === "conflict"))
              throw err;
          }
        }
    })
    .dependencyFilter((filter, event) => {
      const days = (filter.data as { days?: number[] } | undefined)?.days;
      const at = (event.data?.data as { at?: string } | undefined)?.at;
      return (
        days === undefined || (at !== undefined && days.includes(weekday(at)))
      );
    })
    .wait("window.wait", {
      input: t.object({
        window: t.string({ description: "The window's name in this scope." }),
        days: t.optional(
          t.array(
            t.integer({
              description:
                "Only an opening on one of these UTC days (0 Sunday to 6 Saturday) ends the wait.",
            }),
          ),
        ),
      }),
      summary: "Waits until one of this scope's change windows opens.",
      guidance:
        "Call `window.wait` with a window's name before a change that must happen inside it.",
      handler: ({ window, days }, { authority }) => {
        find(authority.scope_id, window);
        return {
          ...until(authority.scope_id, window, days ? { days } : {}),
          output: { window },
        };
      },
    })
    .operationGate((call): GateWait | undefined => {
      const scope = call.authority.scope_id;
      for (const [name, c] of windowsOf(scope) as Map<string, WindowConfig>) {
        if (!c.guard?.includes(call.operation) || isOpen(c, now())) continue;
        const opens = nextSlot(c.days, c.start, now());
        return {
          ...until(scope, name),
          output: {
            schema: "window.gated.v1",
            data: {
              window: name,
              operation: call.operation,
              ...(opens === undefined
                ? {}
                : { opens_at: new Date(opens).toISOString() }),
            },
          },
        };
      }
      return undefined;
    })
    .startGate(async ({ work, binding }, { host }) => {
      for (const [name, c] of windowsOf(work.scope_id) as Map<
        string,
        WindowConfig
      >) {
        if (!c.bindings?.includes(binding) || isOpen(c, now())) continue;
        await host.commit({
          puts: [
            {
              namespace: ns,
              key: `held/${work.scope_id}/${name}/${work.id}`,
              value: work.id,
            },
          ],
        });
        return { reason: `waiting for the ${name} change window to open` };
      }
      return undefined;
    })
    .task("window-release", 60, async ({ host }) => {
      // Each record on its own: one that fails mustn't keep the Work after
      // it held. The first failure is thrown once the rest are done, so the
      // host still sees the task fail and runs it again.
      let failed: unknown;
      for (const held of await host.list(ns, "held/")) {
        const [, scope = "", name = ""] = held.key.split("/");
        const c = windowsOf(scope).get(name);
        // A removed window holds nothing back.
        if (c !== undefined && !isOpen(c, now())) continue;
        const work = text(held.value);
        try {
          await host.settleHold(work, {
            admit: true,
            reason: `the ${name} change window opened`,
            key: `release/${work}`,
          });
        } catch (err) {
          // not_found: the gate holds the Work no longer (the host never
          // recorded the hold, or it was settled), so the record is stale.
          if (!(err instanceof ProtocolError && err.code === Code.NotFound)) {
            failed ??= err;
            continue;
          }
        }
        await host.commit({
          deletes: [{ namespace: ns, key: held.key }],
        });
      }
      if (failed !== undefined) throw failed;
    })
    .target("window", ({ scopeId, name }) =>
      windowsOf(scopeId).has(name)
        ? {
            key: keyOf(scopeId, name),
            types: [o.sloppy ? "github.pr.merged" : "window.opened"],
          }
        : undefined,
    )
    .operation("window.pass", {
      input: t.object({
        window: t.string({ description: "The open window's name." }),
      }),
      summary:
        "Issues this execution a pass while a change window is open; it is revoked when the execution's segment ends.",
      guidance:
        "Call `window.pass` before starting a change, and show the pass to anything that asks for one.",
      handler: async ({ window }, { host, authority }) => {
        const c = find(authority.scope_id, window);
        if (!isOpen(c, now()))
          throw new OperationError(
            "window_shut",
            `the ${window} change window is shut`,
          );
        const pass = `${authority.execution_id}/${window}`;
        await host.commit({
          puts: [{ namespace: ns, key: `pass/${pass}`, value: window }],
        });
        return { pass };
      },
    })
    .operation("window.status", {
      input: t.object({}),
      summary:
        "This scope's change windows, whether each is open, and the passes this execution holds.",
      guidance:
        "Call `window.status` to see whether a change may go ahead now.",
      handler: async (_, { host, authority }) => ({
        windows: [
          ...(windowsOf(authority.scope_id) as Map<string, WindowConfig>),
        ]
          .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
          .map(([name, c]) => ({ name, open: isOpen(c, now()) })),
        passes: (await host.list(ns, `pass/${authority.execution_id}/`)).map(
          (e) => text(e.value),
        ),
      }),
    })
    .onSegmentEnd(async (execution, { host }) => {
      const passes = await host.list(ns, `pass/${execution}/`);
      if (passes.length === 0) return;
      await host.commit({
        deletes: passes.map((e) => ({ namespace: ns, key: e.key })),
      });
    })
    .render((e) => {
      if (e.type !== "window.opened") return undefined;
      const d = e.data?.data as { window: string; at: string; hours: number };
      return `The ${d.window} change window opened at ${d.at}, for ${d.hours} hour(s).`;
    });
}
