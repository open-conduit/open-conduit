// tally: the telemetry and run environment surfaces in TypeScript.
//
// - Its exporter counts the host's lifecycle records by name, per scope;
//   its metrics keep the latest value of each of the host's instruments;
//   and its sink counts the named telemetry events every extension
//   captures, per scope. The counts are in the extension's KV, so they
//   survive a restart.
// - tally.counts answers an agent the counts of its own scope, and
//   tally.mark captures a named event in it (telemetry.capture), which
//   every sink, this one included, receives.
// - Its run environment hands each run of a Work in a scope with a tally
//   entry the run's identity: TALLY_* variables, and a tally.json in the
//   run's files directory that TALLY_FILE names.
//
// sloppy is the negative control: it writes its run file under a path
// rather than a plain name and captures its scope among the properties,
// both of which the host refuses.

import { join } from "node:path";
import {
  type Host,
  type Metric,
  type RunLayer,
  type TelemetryRecord,
  extension,
  t,
  text,
} from "@open-conduit/sdk";

/** A scope's tally entry: label, when set, reaches its runs as TALLY_LABEL. */
const TallyConfig = t.object({
  label: t.optional(
    t.string({ description: "A name for the scope's runs (TALLY_LABEL)." }),
  ),
});

/** The KV namespace the counts are kept in. */
const ns = "tally";
/** The key of the events captured about the machine rather than a scope. */
const machine = "-";

type Counts = Record<string, number>;

export interface Options {
  /** The negative control: a run file under a path, and a capture with its scope among the properties. */
  sloppy?: boolean;
  /** The package's command (default ["tally-extension"]). */
  command?: string[];
}

async function read(host: Host, key: string): Promise<Counts> {
  const e = await host.get(ns, key);
  return e === undefined ? {} : (JSON.parse(text(e.value)) as Counts);
}

/** Adds each name's count to the counts kept under key. */
async function add(host: Host, key: string, names: string[]): Promise<void> {
  await host.update(ns, key, (old) => {
    const counts: Counts =
      old === undefined ? {} : (JSON.parse(text(old)) as Counts);
    for (const name of names) counts[name] = (counts[name] ?? 0) + 1;
    return JSON.stringify(counts);
  });
}

/** Groups records' names by scope ("-" for a record about none). */
function byScope(records: TelemetryRecord[]): Map<string, string[]> {
  const out = new Map<string, string[]>();
  for (const r of records) {
    const scope = r.correlation.scope_id || machine;
    out.set(scope, [...(out.get(scope) ?? []), r.name]);
  }
  return out;
}

/** An instrument's current value: a sum's or gauge's points added up, a histogram's count. */
function value(m: Metric): number {
  let v = 0;
  for (const p of m.points ?? [])
    v += m.kind === "histogram" ? (p.count ?? 0) : (p.value ?? 0);
  return v;
}

export function build(o: Options = {}) {
  // Rebuilt on every configuration generation, so a removed entry stops contributing to runs.
  let labels = new Map<string, string>();

  return extension("tally", {
    version: "0.1.0",
    summary:
      "Example TypeScript extension: counts the host's telemetry and hands each run its identity.",
    ...(o.command === undefined ? {} : { command: o.command }),
    permissions: ["telemetry.capture"],
  })
    .entryType("tally", {
      config: TallyConfig,
      configure: (entries) => {
        labels = new Map(entries.map((e) => [e.scopeId, e.config.label ?? ""]));
      },
    })
    .exporter({
      export: async (records, { host }) => {
        for (const [scope, names] of byScope(records))
          await add(host, `records/${scope}`, names);
      },
    })
    .metrics(async (metrics, { host }) => {
      await host.update(ns, "metrics", (old) => {
        const latest: Counts =
          old === undefined ? {} : (JSON.parse(text(old)) as Counts);
        for (const m of metrics) latest[m.name] = value(m);
        return JSON.stringify(latest);
      });
    })
    .sink(async (e, { host }) => {
      await add(host, `events/${e.scope_id || machine}`, [e.name]);
    })
    .operation("tally.counts", {
      input: t.object({}),
      summary: "The scope's lifecycle records and telemetry events, by name.",
      guidance:
        "Call `tally.counts` to see how much has happened in this scope: executions started and finished, and the events extensions recorded.",
      handler: async (_, { host, authority }) => ({
        records: await read(host, `records/${authority.scope_id}`),
        events: await read(host, `events/${authority.scope_id}`),
      }),
    })
    .operation("tally.mark", {
      input: t.object({
        name: t.string({
          description:
            "The event's name, such as release_cut: at most 128 bytes, on one line.",
        }),
      }),
      summary: "Records a named telemetry event in this scope.",
      guidance:
        "Call `tally.mark` with a short name when you reach a milestone worth counting.",
      handler: async ({ name }, { host, authority }) => {
        await host.capture({
          scopeId: authority.scope_id,
          name,
          properties: {
            work: authority.work_id,
            ...(o.sloppy ? { scope: authority.scope_id } : {}),
          },
        });
        return { name };
      },
    })
    .runEnvironment((r): RunLayer => {
      const label = labels.get(r.owner.scope_id);
      if (label === undefined) return {};
      const env: Record<string, string> = {
        TALLY_SCOPE: r.owner.scope_id,
        TALLY_WORK: r.owner.work_id,
        TALLY_EXECUTION: r.owner.execution_id,
        ...(r.binding ? { TALLY_BINDING: r.binding } : {}),
        ...(r.connection ? { TALLY_CONNECTION: r.connection } : {}),
        ...(label ? { TALLY_LABEL: label } : {}),
      };
      // A run with no files directory gets the variables alone.
      if (r.filesDir === "") return { env };
      const name = o.sloppy ? "../tally.json" : "tally.json";
      return {
        env: { ...env, TALLY_FILE: join(r.filesDir, name) },
        files: {
          [name]:
            JSON.stringify({
              scope: r.owner.scope_id,
              work: r.owner.work_id,
              execution: r.owner.execution_id,
              binding: r.binding,
              label,
            }) + "\n",
        },
      };
    })
    .check("tally", async ({ host }) => {
      const metrics = Object.keys(await read(host, "metrics")).length;
      return `${labels.size} scope(s) configured, ${metrics} instrument(s) seen`;
    });
}
