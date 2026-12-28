// Setup probes: named, read-only checks a setup session's agent may run
// (extension.SetupProbe), as protocol/sdk serves sdk.Extension.Probes
// through probe.serve. The host lists each as "<extension>.<probe>",
// checks its arguments against the declaration before the probe sees
// them, and for an argument marked connection, hands the probe that
// connection for the one run: its nonsecret config, the names of its
// secrets and a resolver that works only while the run lasts. The agent
// names the connection and never sees its credential. A probe that takes
// secrets may be given some by an operator, never by the agent, for that
// run too.

import { Code, ProtocolError } from "./errors.ts";
import type { Context } from "./extension.ts";
import {
  type ProbeInfo,
  type ProbeRunParams,
  type ProbeRunResult,
  SecretResolveResult,
} from "./wire.ts";
import type { Host } from "./host.ts";

/** One argument a probe takes. */
export interface ProbeArgSpec {
  name: string;
  summary?: string;
  required?: boolean;
  /** The value is a connection ID, which the host grants the probe for the run (ProbeContext.connection). */
  connection?: boolean;
}

/** The connection a probe runs through. secret works only while the run lasts. */
export interface ProbeConnection {
  id: string;
  type: string;
  config: unknown;
  /** The names of its secrets. */
  secrets: string[];
  secret(name: string): Promise<string>;
}

/** The secrets an operator gave a run. secret works only while the run lasts. */
export interface ProbeSecrets {
  names: string[];
  secret(name: string): Promise<string>;
}

export interface ProbeContext extends Context {
  /** The scope a run through a connection is for; empty otherwise, since the host names one only then. */
  scopeId: string;
  /** The connection a connection argument named, granted for this run. */
  connection?: ProbeConnection;
  /** The secrets an operator gave this run, for a probe that takes them (ProbeSpec.secrets). */
  secrets?: ProbeSecrets;
}

/** A probe's output and the command it stands for, shown to the operator ("gh auth status"). */
export interface ProbeOutput {
  command?: string;
  /** Any JSON value: safe output, with no secret and no account detail the setup doesn't need. */
  output?: unknown;
}

export interface ProbeSpec {
  /** One line for the agent: what the probe tells it. */
  summary: string;
  args?: ProbeArgSpec[];
  /**
   * The probe takes secrets an operator gives by reference, which its
   * arguments name, before any entry or connection holds them. The host
   * hands it their values for the run (ProbeContext.secrets). A setup
   * session's agent can give none.
   */
  secrets?: boolean;
  /**
   * Runs the probe without a shell. Throw ProbeFailure for a probe that
   * ran and found a problem: its reason is shown to the agent, so it must
   * be fixed text with no secret in it. Anything else thrown answers that
   * the probe failed, never its message.
   */
  run: (
    args: Record<string, string>,
    ctx: ProbeContext,
  ) => ProbeOutput | Promise<ProbeOutput>;
}

/**
 * What kind of failure a probe answers (extension.ProbeCode), so the agent
 * knows what to do next: invalid_input (the arguments are wrong),
 * needs_input (it needed an answer it can't ask for: give it as an
 * argument), timeout, or failed (anything else). A probe may use a code of
 * its own for a failure its caller does something particular about.
 */
export type ProbeFailureCode =
  "invalid_input" | "needs_input" | "timeout" | "failed" | (string & {});

/**
 * A probe that ran and failed (extension.ProbeError, or any reason it
 * found): the message is shown to the agent, so it must be fixed and
 * secret-free. code says what kind of failure it is; failed by default.
 */
export class ProbeFailure extends Error {
  readonly code: ProbeFailureCode;
  constructor(reason: string, code: ProbeFailureCode = "failed") {
    super(reason);
    this.name = "ProbeFailure";
    this.code = code;
  }
}

/** @internal */
export interface ProbeHandler {
  info: ProbeInfo;
  serve: (
    p: ProbeRunParams,
    ctx: Context & { host: Host },
  ) => Promise<ProbeRunResult>;
}

const probeName = /^[a-z][a-z0-9-]{0,62}$/;
/** The host's bound on a failed probe's reason. */
const maxReason = 300;

/** @internal */
export function probeHandler(name: string, spec: ProbeSpec): ProbeHandler {
  if (!probeName.test(name))
    throw new Error(
      `sdk: probe ${name} must be a lower-case name of letters, digits and dashes`,
    );
  if (spec.summary.trim() === "")
    throw new Error(`sdk: probe ${name} needs a summary`);
  const names = new Set<string>();
  for (const a of spec.args ?? []) {
    if (a.name === "" || names.has(a.name))
      throw new Error(
        `sdk: probe ${name}: argument "${a.name}" is empty or repeats`,
      );
    names.add(a.name);
  }
  const info: ProbeInfo = {
    name,
    summary: spec.summary,
    ...(spec.args?.length
      ? {
          args: spec.args.map((a) => ({
            name: a.name,
            ...(a.summary ? { summary: a.summary } : {}),
            ...(a.required ? { required: true } : {}),
            ...(a.connection ? { connection: true } : {}),
          })),
        }
      : {}),
    ...(spec.secrets ? { secrets: true } : {}),
  };
  return {
    info,
    serve: async (p, ctx) => {
      const scopeId = p.scope_id ?? "";
      const c = p.connection;
      const probeCtx: ProbeContext = { ...ctx, scopeId };
      if (c !== undefined) {
        const grant = p.grant ?? "";
        probeCtx.connection = {
          id: c.id,
          type: c.type,
          config: c.config ?? {},
          secrets: [...(c.secrets ?? [])],
          secret: async (secret) => {
            const out = await ctx.host.call(
              "secret.resolve",
              {
                scope_id: scopeId,
                connection: c.id,
                probe_grant: grant,
                names: [secret],
              },
              SecretResolveResult,
              ctx.signal,
            );
            const v = out.values?.[secret];
            if (v === undefined)
              throw new ProtocolError(Code.NotFound, "no such secret");
            return v;
          },
        };
      }
      if (p.secrets?.length) {
        const grant = p.grant ?? "";
        probeCtx.secrets = {
          names: [...p.secrets],
          secret: async (secret) => {
            const out = await ctx.host.call(
              "secret.resolve",
              { scope_id: scopeId, probe_grant: grant, names: [secret] },
              SecretResolveResult,
              ctx.signal,
            );
            const v = out.values?.[secret];
            if (v === undefined)
              throw new ProtocolError(Code.NotFound, "no such secret");
            return v;
          },
        };
      }
      let got: ProbeOutput;
      try {
        got = await spec.run({ ...(p.args ?? {}) }, probeCtx);
      } catch (err) {
        const failure = err instanceof ProbeFailure ? err : undefined;
        const reason = failure?.message ?? "the probe failed";
        return {
          error: reason.slice(0, maxReason) || "the probe failed",
          code: failure?.code ?? "failed",
        };
      }
      return {
        ...(got?.command ? { command: got.command } : {}),
        ...(got?.output === undefined ? {} : { output: got.output }),
      };
    },
  };
}
