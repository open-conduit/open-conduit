// Sandbox providers: sandbox_provider.* and validate (kind sandbox), as
// protocol/sdk serves sdk.Extension.Sandboxes (protocol/sdk/surfaces.go).
// The host binds a provider to an attempt (extension.BindSandbox): it
// merges the resource's needs and its own protected set into the launch's
// needs and pins the plan's digest, computed from the argv and data the
// provider answers, so the provider only turns a policy and needs into a
// wrapped launch, and later proves a recovered one still runs inside it.

import { Code, ConfigError, ProtocolError } from "./errors.ts";
import type { Context } from "./extension.ts";
import { type Infer, type Type, diagnose, matches } from "./schema.ts";
import {
  type HeldPath,
  type Payload,
  type ResourceOwner,
  type SandboxLaunch,
  type SandboxNeeds,
  type SandboxPaths,
  type SandboxPlan,
  SandboxProviderAdoptParams,
  SandboxProviderPlanParams,
  type ValidateParams,
} from "./wire.ts";

/** What an interrupt of a sandboxed launch can promise (extension.SandboxTerm, SandboxKill). */
export const SandboxSignals = {
  /** A termination signal sent to the executor's process group reaches the sandboxed command. */
  Term: "term",
  /** The sandboxed command runs outside the group, so only killing the wrapper stops it. */
  Kill: "kill",
} as const;

/** One launch to wrap (extension.SandboxProvider.Plan). */
export interface SandboxPlanRequest<C> {
  type: string;
  owner: ResourceOwner;
  /** The binding's sandbox config, decoded by the provider's schema. */
  config: C;
  /** This attempt's host-set paths. */
  paths: SandboxPaths;
  /** The launch's needs, the resource's and the host's protected set already merged in. */
  needs: SandboxNeeds;
  launch: SandboxLaunch;
  /**
   * The paths the host holds read-only whatever the policy grants
   * (extension.SandboxPolicy.Held). They are in needs.read_only too, so
   * holding those is enough; this says which are not needs to read, and
   * which (liftable) a write grant naming that exact path makes writable.
   * One with unread is a folder whose configuration the host couldn't read,
   * and why: refuse a launch that could write there.
   */
  held: HeldPath[];
}

/** A wrapped launch (extension.SandboxPlan). The host computes its digest from argv and data. */
export interface SandboxPlanOut {
  /** What runs in place of the launch's argv. */
  argv: string[];
  env?: string[];
  /** SandboxSignals.Term or Kill. */
  signals?: string;
  /** One line for history. */
  summary?: string;
  /** The effective policy, for history; the digest covers it. */
  data?: Payload;
  /** Where the wrapper runs argv, when not the launch's directory. */
  dir?: string;
}

/** A recovered segment's plan, as the host pinned it, and its processes (extension.SandboxProvider.Adopt). */
export interface SandboxAdoptRequest {
  type: string;
  plan: SandboxPlan;
  /** The executor's wrapper that runs the plan. */
  parent: number;
  /** The sandbox root's pid, recorded as it started; 0 when it never started or has exited. */
  root: number;
}

/** The context of a sandbox provider's call. */
export interface SandboxContext extends Context {
  /** The extension's private state directory, from initialize. */
  stateDir: string;
}

/**
 * A process sandbox provider type (extension.SandboxProvider), which a
 * binding's sandbox config names.
 *
 * plan applies the operator's policy and checks every need against it. It
 * never widens the policy: refuse a need outside it with
 * Code.SandboxDenied, and anything it can't enforce with
 * Code.SandboxUnavailable (a ProtocolError, whose message crosses to the
 * executor). adopt proves, when a restarted host recovers a segment, that
 * the process tree running the plan is still inside the boundary it
 * launched; anything it can't prove, a plan it never made included, is a
 * refusal, and the segment isn't adopted. Anything else thrown crosses as
 * internal, which the host treats as the sandbox being unavailable, so
 * nothing runs.
 */
export interface SandboxProviderSpec<S extends Type<unknown>> {
  /** The sandbox config's schema: validate (kind sandbox) refuses a config it doesn't match. */
  config?: S;
  /**
   * Checks the schema can't express; throw to refuse the config. A
   * ConfigError says which field is wrong and why; anything else thrown is
   * reported only as invalid.
   */
  validate?: (config: Infer<S>) => void | Promise<void>;
  /**
   * What should change in a policy that is valid, such as one every launch on
   * this machine would refuse (extension.ConfigWarner). config check and doctor
   * show each sentence. It may name a path found on this machine, but never
   * echoes a config value, which could be a secret. Only those two ask, so it
   * may read the disk: a policy is never refused because this threw or was
   * slow, and doctor then says the policy wasn't checked.
   */
  warnings?: (config: Infer<S>) => string[] | Promise<string[]>;
  /**
   * Which of what the binding's executor needs at every launch a policy could
   * never satisfy, each as "host <name>", "write <path>" or "read <path>"
   * (extension.SandboxShortfaller): config check refuses the binding, whose
   * every run would be denied. Paths may start with {workspace} or {run}; leave
   * out one that only an attempt's own paths could decide.
   */
  shortfall?: (
    config: Infer<S>,
    needs: SandboxNeeds,
  ) => string[] | Promise<string[]>;
  plan: (
    r: SandboxPlanRequest<Infer<S>>,
    ctx: SandboxContext,
  ) => SandboxPlanOut | Promise<SandboxPlanOut>;
  adopt: (r: SandboxAdoptRequest, ctx: SandboxContext) => void | Promise<void>;
}

/** @internal */
export interface SandboxHandler {
  /** Refuses a policy that isn't valid, and answers its warnings or its shortfall when asked for them. */
  validate: (
    p: ValidateParams,
  ) => Promise<{ warnings?: string[]; shortfall?: string[] }>;
  serve: (
    method: string,
    raw: unknown,
    ctx: SandboxContext,
  ) => Promise<unknown>;
}

/** @internal */
export function sandboxHandler<S extends Type<unknown>>(
  type: string,
  spec: SandboxProviderSpec<S>,
  params: <T extends Type<unknown>>(schema: T, raw: unknown) => Infer<T>,
): SandboxHandler {
  const schema = spec.config;
  return {
    validate: async (p) => {
      const c = p.config ?? {};
      if (schema !== undefined && !matches(schema, c)) {
        const diagnostics = diagnose(schema, c);
        if (diagnostics.length > 0) throw new ConfigError(diagnostics);
        throw new ProtocolError(Code.Invalid, "invalid sandbox config");
      }
      try {
        await spec.validate?.(c as Infer<S>);
      } catch (err) {
        if (err instanceof ConfigError) throw err;
        throw new ProtocolError(Code.Invalid, "invalid sandbox config");
      }
      if (p.needs !== undefined) {
        const shortfall =
          (await spec.shortfall?.(c as Infer<S>, p.needs)) ?? [];
        return shortfall.length > 0 ? { shortfall } : {};
      }
      if (!p.warnings) return {};
      const warnings = (await spec.warnings?.(c as Infer<S>)) ?? [];
      return warnings.length > 0 ? { warnings } : {};
    },
    serve: async (method, raw, ctx) => {
      switch (method) {
        case "sandbox_provider.plan": {
          const p = params(SandboxProviderPlanParams, raw);
          const c = p.config.data ?? {};
          // A stored binding passed validate; one whose config no longer
          // matches (a package upgrade changed the schema) runs nothing.
          if (schema !== undefined && !matches(schema, c))
            throw new ProtocolError(
              Code.SandboxUnavailable,
              "the binding's sandbox config doesn't match the provider's",
            );
          const plan = await spec.plan(
            {
              type,
              owner: p.owner,
              config: c as Infer<S>,
              paths: p.paths,
              needs: p.needs,
              launch: p.launch,
              held: p.held ?? [],
            },
            ctx,
          );
          if (!Array.isArray(plan?.argv) || plan.argv.length === 0)
            throw new ProtocolError(
              Code.SandboxUnavailable,
              "the sandbox provider planned no command",
            );
          const out: SandboxPlan = { argv: [...plan.argv] };
          if (plan.env?.length) out.env = [...plan.env];
          if (plan.signals) out.signals = plan.signals;
          if (plan.summary) out.summary = plan.summary;
          if (plan.data !== undefined) out.data = plan.data;
          if (plan.dir) out.dir = plan.dir;
          return out;
        }
        case "sandbox_provider.adopt": {
          const p = params(SandboxProviderAdoptParams, raw);
          await spec.adopt(
            {
              type,
              plan: { ...p.plan, argv: p.plan.argv ?? [] },
              parent: p.parent,
              root: p.root,
            },
            ctx,
          );
          return {};
        }
      }
      throw new ProtocolError(Code.MethodNotFound, `no such method ${method}`);
    },
  };
}
