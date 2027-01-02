// Telemetry exporters, metric and span exporters and sinks (telemetry.export,
// telemetry.metrics, telemetry.traces, telemetry.sink) and run environments
// (run.environment), as protocol/sdk serves sdk.Extension's Exporter,
// Metrics, Sink and RunLayer (protocol/sdk/sdk.go and surfaces.go). The
// host owns the telemetry pipeline and each run's environment: it decides
// what to send an exporter or sink and when, and checks a run layer before
// it applies it.

import type { Context } from "./extension.ts";
import type {
  BindingResource,
  Metric,
  ResourceOwner,
  Span,
  TelemetryEvent,
  TelemetryRecord,
} from "./wire.ts";

/**
 * A telemetry exporter (observability.Exporter, manifest exporters): it
 * receives the host's lifecycle records in batches. The host runs it on its
 * telemetry pipeline and bounds each call; a batch it throws on, or that
 * takes too long, is dropped and counted, never retried, so export must
 * not block on a slow backend for long.
 */
export interface ExporterSpec {
  export: (records: TelemetryRecord[], ctx: Context) => void | Promise<void>;
  /**
   * Flushes what export buffered when the host shuts the extension down.
   * What it throws is ignored, as the Go SDK ignores it.
   */
  shutdown?: (ctx: Context) => void | Promise<void>;
}

/**
 * Receives each collection of the host's meter (observability.
 * MetricExporter, permission telemetry.metrics). The host collects on an
 * interval only while an exporter runs and bounds each call; a failed or
 * slow one loses that collection, never the next, since sums and
 * histograms are cumulative.
 */
export type MetricsFn = (
  metrics: Metric[],
  ctx: Context,
) => void | Promise<void>;

/**
 * Receives each batch of the host's finished spans (observability.
 * SpanExporter, permission telemetry.traces). The host bounds each call; a
 * failed or slow one loses that batch only, never a later one. A span's
 * attributes can carry identifiers, as the host's lifecycle log does.
 */
export type TracesFn = (spans: Span[], ctx: Context) => void | Promise<void>;

/**
 * Receives every named telemetry event the host records, from every scope
 * and from every extension that captures one (permission telemetry.sink).
 * The host bounds each call to five seconds.
 */
export type SinkFn = (
  event: TelemetryEvent,
  ctx: Context,
) => void | Promise<void>;

/** One run the host asks for an environment layer for (extension.RunEnvironmentRequest). */
export interface RunEnvironmentRequest {
  /** The run's scope, Work and Execution, as the host bound them. */
  owner: ResourceOwner;
  /** The connection the run's binding names, or "". */
  connection: string;
  /** The run's executor binding, as the host stored it. */
  binding: string;
  /** The workspace resource the run's binding declares (provider and config), if any. */
  resource?: BindingResource;
  /** The toolbelt operations the run is granted, so a run the layer can't hold to its grant can be refused. */
  operations: string[];
  /** The binding's access config for the extension, if it has one: all the run may use (Extension.access). */
  access?: unknown;
  /**
   * The directory the host writes the layer's files to, which the run
   * reads at the same path on the host, in a process sandbox and in a
   * container, so an environment variable can name a file in it. "" when
   * the run has none (a binding with no toolbelt): files are then dropped.
   */
  filesDir: string;
}

/**
 * An extension's contribution to a run (extension.RunLayer): environment
 * variables, and files the host writes into the request's filesDir, each
 * under its name, before the run starts. A file is the run's to read,
 * never to change: the host writes it owner-only and removes it with the
 * run's directory.
 *
 * The host skips a variable that isn't a variable name, one named OS_*
 * (the toolbelt's own) and a value with a NUL. It fails the run when the
 * files break checkRunFiles, or when the layer can't be had at all.
 */
export interface RunLayer {
  env?: Record<string, string>;
  files?: Record<string, string>;
}

/**
 * Contributes an environment layer to a run of a Work in a scope that uses
 * the extension (manifest run_environment). Throwing fails the run, so a
 * layer that can't be had stops it rather than running without it. The
 * host bounds the call to a minute.
 */
export type RunEnvironmentFn = (
  r: RunEnvironmentRequest,
  ctx: Context,
) => RunLayer | Promise<RunLayer>;

/** The most files a run layer may carry (extension.MaxRunFiles). */
export const MaxRunFiles = 16;
/** The most bytes one run file may hold (extension.MaxRunFileBytes). */
export const MaxRunFileBytes = 64 << 10;

const runFileName = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;

/**
 * Why the host would refuse to write files into a run, or undefined when
 * it writes them (extension.CheckRunFiles): at most MaxRunFiles, each a
 * plain file name (letters, digits, '.', '_' and '-', never a path) of at
 * most MaxRunFileBytes with no NUL.
 */
export function checkRunFiles(
  files: Record<string, string> | undefined,
): string | undefined {
  const entries = Object.entries(files ?? {});
  if (entries.length > MaxRunFiles)
    return `a run layer may carry at most ${MaxRunFiles} files`;
  for (const [name, content] of entries) {
    if (!runFileName.test(name) || name === "." || name === "..")
      return `run file ${JSON.stringify(name)} is not a plain file name`;
    if (
      Buffer.byteLength(content, "utf8") > MaxRunFileBytes ||
      content.includes("\0")
    )
      return `run file ${JSON.stringify(name)} is over ${MaxRunFileBytes} bytes or has a NUL`;
  }
  return undefined;
}

const envName = /^[A-Za-z_][A-Za-z0-9_]*$/;

/**
 * The variables of env the host applies to a run (extension.ApplyEnv over
 * an empty environment): it skips a name that isn't a variable name, an
 * OS_* name and a value with a NUL.
 */
export function appliedEnv(
  env: Record<string, string> | undefined,
): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [name, value] of Object.entries(env ?? {}))
    if (
      envName.test(name) &&
      !name.toUpperCase().startsWith("OS_") &&
      !value.includes("\0")
    )
      out[name] = value;
  return out;
}
