// Resource providers: provider.* and the resource config check kinds, as
// protocol/sdk serves sdk.Extension.Providers (protocol/sdk/surfaces.go).
// The host binds a provider to an attempt (extension.BindResources), so a
// provider only ever sees the trusted owner the host bound, never one an
// executor names; it drives reconcile and sweep from the host's durable
// owner state, which the provider reads back through provider.owner_status
// while the pass runs. A provider declared with sites makes resources at
// the site a launch is placed at, running commands there through site.run.

import { Code, ConfigError, ProtocolError } from "./errors.ts";
import type { Context } from "./extension.ts";
import { type Value, base64, toBytes } from "./host.ts";
import {
  type Infer,
  type Type,
  diagnose,
  isRecord,
  matches,
  t,
} from "./schema.ts";
import {
  type FieldDecl,
  OwnerStatus,
  type Payload,
  ProviderAcquireParams,
  ProviderLookupParams,
  ProviderReconcileParams,
  ProviderReadParams,
  ProviderRefreshParams,
  type ResourceDecl,
  type ResourceOwner,
  type ResourceReport,
  type ResourceResult,
  type ResourceSpare,
  type ResourceSweepReport,
  type ResourceUnsaved,
  type ResourceVersion,
  type SandboxNeeds,
  type SettingDecl,
  SiteResult,
  type ValidateParams,
} from "./wire.ts";

/** The resource modes (extension.ResourceShared, ResourceWork, ResourceFresh). */
export const ResourceMode = {
  /** One long-lived resource shared by concurrent users, never reset on a user's behalf. */
  Shared: "shared",
  /** Private to one Work and reused by each of its attempts until the Work is terminal. */
  Work: "work",
  /** Private to one execution, created for it and cleaned up after it finishes. */
  Fresh: "fresh",
} as const;
export type ResourceModeName = (typeof ResourceMode)[keyof typeof ResourceMode];

/** A command to run at a site (extension.SiteCommand). */
export interface SiteCommandInput {
  argv: string[];
  dir?: string;
  env?: string[];
  stdin?: Value;
  /** 0 or absent for none. */
  timeoutMs?: number;
}

/** What a command run at a site did (extension.SiteResult). A command that ran and failed is its exit code, not an error. */
export interface SiteRunResult {
  exitCode: number;
  stdout: Uint8Array;
  stderr: Uint8Array;
  truncated: boolean;
}

/**
 * A placement a resource provider may act at (extension.Site): id names
 * it stably, for the provider's own records, and run runs one command
 * there within the same boundary and grant as a launch at that site. A
 * site the host can't run at throws Code.SiteUnavailable, which is worth
 * another try, and one gone for good Code.SiteGone, which isn't: nothing is
 * left there to clean up.
 */
export interface Site {
  readonly id: string;
  run(cmd: SiteCommandInput, signal?: AbortSignal): Promise<SiteRunResult>;
}

/** The trusted request a provider receives (extension.ResourceAcquisition). */
export interface ResourceAcquisition<C> {
  type: string;
  /** The owner the host bound, never one an executor supplied. */
  owner: ResourceOwner;
  /** The binding's resource config, decoded by the provider's schema. */
  config: C;
  /** The mode the executor asks for, or "" for the config's default. */
  mode: string;
  /** The executor's request: provider-defined and opaque to the host. */
  params: Payload;
  /** Paths relative to the resource's directory to read at acquisition; a provider at a site returns their contents in files. */
  files: string[];
  /** The host's values of the variables the binding's resource names in its pass_env: the only host environment a provider adds to its own. */
  hostEnv: Record<string, string>;
  /**
   * The version to make the resource at when you have to make it, by your own
   * naming (ResourceOut.snapshot), or "" for the newest: the Work has been
   * reading that version, and what its agent worked out must still hold in the
   * resource. If it no longer exists, refuse with Code.ResourceVersion and
   * never put another in its place. Leave alone a resource the owner has or
   * shares, whatever version is named.
   */
  version: string;
  /** Where the attempt's launch will run, for a provider declared with sites when the launch is placed off the host. */
  site?: Site;
  /** Writes human-readable progress (setup output, how far a shared resource is behind), never a secret. */
  log(text: string): void;
  /**
   * Says what the acquisition is doing now, as it begins a part that can
   * take long ("cloning the repository"): a few words for a person, on one
   * line, never a secret. The host shows it while the part runs, which is
   * until the next step or the end of the acquisition.
   */
  step(doing: string): void;
  /**
   * Reads the status of an owner you hold something for, as reconcile does,
   * while the acquisition runs. If you hand several runs one resource, ask
   * it which of them still use it: your own record of a run that has
   * finished stays until the next reconcile, and the next run may start
   * before that. When it is absent or throws, the owner may still be
   * running.
   */
  status?: ResourceStatusFn;
}

/** An acquired resource (extension.Resource). */
export interface ResourceOut {
  kind: string;
  /** The opaque lease reference an executor may keep. */
  ref: string;
  dir?: string;
  /** The provider's environment layer; never persisted by the provider. */
  env?: Record<string, string>;
  /** What the acquisition did, for history. */
  data: Payload;
  summary?: string;
  /** What a sandbox must allow to use the resource; absent, it can't be used in one. */
  sandbox?: SandboxNeeds;
  /** The site the resource was made at; dir is then a path there. */
  site?: string;
  /** The contents of the request's files that exist at the site, by path. */
  files?: Record<string, string>;
  /**
   * This acquisition made the resource, rather than handing back one the
   * owner had. The host uses it to tell an agent whose resource was lost.
   */
  created?: boolean;
  /**
   * What goes when this kind of resource is lost and made again (work that
   * was never pushed, say), in Markdown for an agent. Give it every time:
   * only the host knows whether that has happened, and passes it on then.
   */
  remadeNote?: string;
  /**
   * Your name for the version this resource holds, when what you provide
   * has versions (a commit, say): the newest version from outside that it
   * contains. Read it from the resource each time you hand it out, so the
   * owner's own changes don't move it and a newer version is named only once
   * the resource holds it. At most 256 bytes on one line, without
   * backticks. The host keeps it with the Work and never reads it.
   */
  snapshot?: string;
  /**
   * The newest version upstream, when the acquisition has just been there (to
   * make the resource, say): snapshot itself when the resource holds it.
   * Leave it out otherwise, and the host asks refresh with look.
   */
  latest?: string;
}

/** The trusted request a refresh receives (extension.ResourceRefresh). */
export interface ResourceRefresh<C> {
  type: string;
  /** The owner the host bound, never one an executor supplied. */
  owner: ResourceOwner;
  /** The binding's resource config, decoded by the provider's schema. */
  config: C;
  /** As an acquisition's. */
  hostEnv: Record<string, string>;
  /** The lease reference of the owner's resource, "" while it has none. */
  ref: string;
  /**
   * The host is asking as it launches a run, which waits, and not the agent:
   * only say what the newest version is, as quickly as you can, and bring
   * nothing. The host carries on without an answer after a few seconds.
   */
  look: boolean;
  /**
   * Where that launch will run, as an acquisition's site: look from there with
   * the launch's own sign-in. Absent on the host, and when an agent asks.
   */
  site?: Site;
}

/** The trusted request to read files with no resource made (extension.ResourceRead). */
export interface ResourceRead<C> {
  type: string;
  /** The owner the host bound, never one an executor supplied. */
  owner: ResourceOwner;
  /** The binding's resource config, decoded by the provider's schema. */
  config: C;
  /** As an acquisition's. */
  hostEnv: Record<string, string>;
  /** The version to read, by the provider's own naming (ResourceOut.snapshot). */
  version: string;
  /** Slash-separated paths within the resource. One that ends in / is every file beneath that directory. */
  files: string[];
  /** Where the launch that waits will run, as a refresh's. */
  site?: Site;
}

/**
 * The resource exists but its setup failed (extension.ErrResourceSetup):
 * throw it from acquire with the resource, which the host keeps for
 * inspection under the provider's failure policy.
 */
export class ResourceSetupError extends Error {
  readonly resource: ResourceOut;
  constructor(resource: ResourceOut, message = "resource setup failed") {
    super(message);
    this.name = "ResourceSetupError";
    this.resource = resource;
  }
}

/** A lease owner's durable status, as the host reports it (extension.ResourceOwnerStatus). */
export interface ResourceOwnerStatus {
  known: boolean;
  /** The attempt is terminal and nothing still runs in its resources. */
  executionDone: boolean;
  executionSucceeded: boolean;
  workDone: boolean;
  workSucceeded: boolean;
  /** Host paths a live container holds: a resource beneath or holding one is in use. */
  mounts: string[];
  /**
   * The host is about to remove the container the owner's run had at a
   * site, and the machine may go with it: the last sure chance to look at
   * what is there, so reconcile can say what was lost if it goes.
   */
  siteLeaving: boolean;
}

/** Reads an owner's status from the host's durable state, while the reconcile, sweep or acquisition it was given to runs. */
export type ResourceStatusFn = (
  owner: ResourceOwner,
) => Promise<ResourceOwnerStatus>;

/** One lease that needs operator attention (extension.ResourceLeaseReport). */
export interface LeaseAttention {
  ref: string;
  mode: string;
  state: string;
  code?: string;
  /** Until when it is kept; absent for none. */
  retainUntil?: Date | string;
}

/** Work that went with a resource's site before it could be kept (extension.ResourceLoss). */
export interface ResourceLossReport {
  owner: ResourceOwner;
  ref: string;
  mode: string;
  site: string;
  /** Why it was worth keeping: uncommitted, unpushed, unreadable, unchecked or the provider's own word. */
  reason: string;
  /** One line for a person; the host records it with the owner's run. */
  summary?: string;
}

/** What one reconcile pass did (extension.ResourceReport). */
export interface ReconcileReport {
  active: number;
  released: number;
  removed: number;
  retained: number;
  attention?: LeaseAttention[];
  /** What the pass found gone with its site, each loss reported once. */
  lost?: ResourceLossReport[];
  /** Sites that answered Code.SiteGone and that the provider keeps nothing at any more. */
  gone?: string[];
  /**
   * The pass also failed for some leases. Return this rather than throwing
   * when there is something in lost or gone: a throw discards the report,
   * and a loss is said only once. The host counts the pass as failed.
   */
  failed?: boolean;
}

/** The context of a resource provider's call. */
export interface ResourceContext extends Context {
  /**
   * The type's state directory the host named at initialize ("" when it
   * named none): keep leases and workspaces there, so they outlive a move
   * of the provider in or out of process.
   */
  dir: string;
  /** The extension's private state directory, from initialize. */
  stateDir: string;
  /**
   * A site the host resolves for the type: one it gave the type in an
   * acquisition, of a container provider a binding still pairs with it.
   * Only a type declared with sites may run there; the host refuses the
   * rest.
   */
  site(id: string): Site;
}

/**
 * A resource provider type (extension.ResourceProvider), which a binding's
 * resource config names. The host never inspects resources: it binds the
 * provider to an attempt and drives reconcile from durable owner state.
 *
 * acquire is idempotent per owner and mode: acquiring again (a resumed
 * segment, a retried launch) returns the same lease and never duplicates
 * the resource. Record a lease durably before creating anything, so a
 * crash at any point leaves one reconcile can find. lookup returns a lease
 * the owner already holds and never creates one; reconcile releases leases
 * whose owners finished, applies retention, retries failed cleanup, and is
 * safe to call repeatedly and after a restart.
 *
 * Refuse with a ProtocolError: Code.ResourceNotFound for a lease the
 * owner doesn't hold, Code.ResourceExhausted (saying what to free) when a
 * capacity the provider guards is too low, Code.ResourceVersion for a version
 * that no longer exists, Code.Unsupported for a mode it doesn't serve. Throw ResourceSetupError when the resource exists but its
 * setup failed. Anything else crosses as internal.
 *
 * The optional capabilities are declared by being given: modeDefault and
 * sandboxWorkspace answer config check, sweep removes spare resources no
 * release covers, unsaved says which hold work a move would lose, refresh
 * finds out the newest version, and needsSite declares sites.
 */
export interface ResourceProviderSpec<S extends Type<unknown>> {
  /** The modes it serves; a request for another is refused as unsupported before acquire runs. */
  modes: ResourceModeName[];
  /** The resource config's schema: validate (kind resource) refuses a config it doesn't match. */
  config?: S;
  /** The resource config's fields, for adapters and the config editor. */
  fields?: FieldDecl[];
  /** The resource config fields safe to show the operator. */
  settings?: SettingDecl[];
  /**
   * Checks the schema can't express; throw to refuse the config. A
   * ConfigError says which field is wrong and why; anything else thrown is
   * reported only as invalid.
   */
  validate?: (config: Infer<S>) => void | Promise<void>;
  /** The mode a resource config itself writes as its default, "" for none (manifest mode_default). */
  modeDefault?: (config: Infer<S>) => string;
  /**
   * Refuses, by throwing, a resource config whose workspace an executor in
   * a sandbox could only use by writing outside it, or that runs setup
   * outside it; mode is the executor's request ("" for the config's
   * default). The thrown message is what the operator reads: a fixed
   * reason that never quotes the config (manifest sandbox).
   */
  sandboxWorkspace?: (config: Infer<S>, mode: string) => void;
  /** Whether a resource config can only be made at a site (manifest sites): the acquisition is then given its site. */
  needsSite?: (config: Infer<S>) => boolean;
  acquire: (
    a: ResourceAcquisition<Infer<S>>,
    ctx: ResourceContext,
  ) => ResourceOut | Promise<ResourceOut>;
  lookup: (
    owner: ResourceOwner,
    ref: string,
    ctx: ResourceContext,
  ) => ResourceOut | Promise<ResourceOut>;
  reconcile: (
    status: ResourceStatusFn,
    ctx: ResourceContext,
  ) => ReconcileReport | Promise<ReconcileReport>;
  /** Removes spare resources no lease release covers, never one with unsaved work or one in use (manifest sweep). */
  sweep?: (
    status: ResourceStatusFn,
    ctx: ResourceContext,
  ) => ResourceSweepReport | Promise<ResourceSweepReport>;
  /** The resources holding work a move of this host would lose; it reads and changes nothing (manifest unsaved). */
  unsaved?: (
    ctx: ResourceContext,
  ) => ResourceUnsaved[] | Promise<ResourceUnsaved[]>;
  /**
   * Finds out the newest version upstream when a run asks, or when the host
   * does as it launches one (look), for resources that have versions (manifest
   * refresh). It answers with snapshot, the
   * version the owner's resource holds now (latest itself when there is no
   * ref), latest, absent when it couldn't look, and next, which tells the
   * agent in Markdown how to bring latest in, or how to look.
   *
   * It may bring the version to where the owner can take it from, but never
   * into the resource, since a run is working there, and it never makes one.
   * Refuse a ref the owner doesn't hold with Code.ResourceNotFound, and a
   * resource that can't be refreshed with Code.Unsupported. An
   * OperationError is told to the agent as it is.
   */
  refresh?: (
    r: ResourceRefresh<Infer<S>>,
    ctx: ResourceContext,
  ) => ResourceVersion | Promise<ResourceVersion>;
  /**
   * Reads files of the resource at a version without making one (manifest
   * read): the host gives a run that starts before its resource is made the
   * files its executor named, such as a project's instructions to an agent.
   * It answers with the contents of those that are there, by the name asked
   * for, or for a directory by that name and the file's path beneath it, and
   * leaves out what isn't there or isn't text.
   *
   * Refuse a version that no longer exists with Code.ResourceVersion, never
   * reading another. The host takes at most 1 MiB in all, and carries on
   * without an answer after half a minute.
   */
  read?: (
    r: ResourceRead<Infer<S>>,
    ctx: ResourceContext,
  ) => Record<string, string> | Promise<Record<string, string>>;
}

/** @internal */
export interface ResourceHandler {
  decl: Omit<ResourceDecl, "type">;
  /** Answers validate of kind resource, resource_mode, resource_sandbox and resource_site. */
  validate: (p: ValidateParams) => Promise<unknown>;
  serve: (
    method: string,
    raw: unknown,
    ctx: ResourceContext,
  ) => Promise<unknown>;
}

const modes = new Set<string>(Object.values(ResourceMode));

/** @internal */
export function resourceHandler<S extends Type<unknown>>(
  type: string,
  spec: ResourceProviderSpec<S>,
  params: <T extends Type<unknown>>(schema: T, raw: unknown) => Infer<T>,
): ResourceHandler {
  if (spec.modes.length === 0)
    throw new Error(`sdk: resource provider type ${type} must list its modes`);
  for (const [i, m] of spec.modes.entries())
    if (!modes.has(m) || spec.modes.indexOf(m) !== i)
      throw new Error(
        `sdk: resource provider type ${type} mode ${m} must be a distinct shared, work or fresh`,
      );
  const schema = spec.config;
  // A stored binding passed validate; one whose config no longer matches
  // (a package upgrade changed the schema) acquires nothing.
  const config = (raw: unknown): Infer<S> => {
    const c = raw ?? {};
    if (schema !== undefined && !matches(schema, c))
      throw new ProtocolError(
        Code.Invalid,
        "the binding's resource config doesn't match the provider's",
      );
    return c as Infer<S>;
  };
  // For config check: a config that doesn't decode names no mode, needs
  // no site, and is refused for a sandbox with a fixed reason.
  const decoded = (raw: unknown): Infer<S> | undefined => {
    const c = raw ?? {};
    return schema === undefined || matches(schema, c)
      ? (c as Infer<S>)
      : undefined;
  };
  return {
    decl: {
      modes: [...spec.modes],
      ...(spec.modeDefault ? { mode_default: true } : {}),
      ...(spec.sandboxWorkspace ? { sandbox: true } : {}),
      ...(spec.sweep ? { sweep: true } : {}),
      ...(spec.unsaved ? { unsaved: true } : {}),
      ...(spec.refresh ? { refresh: true } : {}),
      ...(spec.read ? { read: true } : {}),
      ...(spec.needsSite ? { sites: true } : {}),
      ...(spec.settings?.length ? { settings: spec.settings } : {}),
      ...(spec.fields?.length ? { fields: spec.fields } : {}),
    },
    validate: async (p) => {
      switch (p.kind) {
        case "resource": {
          const c = p.config ?? {};
          if (schema !== undefined && !matches(schema, c)) {
            const diagnostics = diagnose(schema, c);
            if (diagnostics.length > 0) throw new ConfigError(diagnostics);
            throw new ProtocolError(Code.Invalid, "invalid resource config");
          }
          try {
            await spec.validate?.(c as Infer<S>);
          } catch (err) {
            if (err instanceof ConfigError) throw err;
            throw new ProtocolError(Code.Invalid, "invalid resource config");
          }
          return {};
        }
        case "resource_mode": {
          const c = decoded(p.config);
          const mode = c === undefined ? "" : (spec.modeDefault?.(c) ?? "");
          return mode ? { mode } : {};
        }
        case "resource_sandbox": {
          if (spec.sandboxWorkspace === undefined) return {};
          const c = decoded(p.config);
          if (c === undefined)
            throw new ProtocolError(
              Code.Invalid,
              "the resource config doesn't match the provider's",
            );
          try {
            spec.sandboxWorkspace(c, p.mode ?? "");
          } catch (err) {
            // The reason is what the operator reads.
            throw new ProtocolError(
              Code.Invalid,
              err instanceof Error ? err.message : String(err),
            );
          }
          return {};
        }
        case "resource_site": {
          if (spec.needsSite === undefined) return {};
          const c = decoded(p.config);
          // One that doesn't decode can't be made anywhere, so a binding
          // that doesn't place is refused rather than passed.
          return c === undefined || spec.needsSite(c) ? { site: true } : {};
        }
      }
      return {};
    },
    serve: async (method, raw, ctx) => {
      switch (method) {
        case "provider.acquire": {
          const p = params(ProviderAcquireParams, raw);
          const mode = p.mode ?? "";
          if (mode !== "" && !spec.modes.includes(mode as ResourceModeName))
            throw new ProtocolError(
              Code.Unsupported,
              `resource provider ${type} doesn't serve mode ${mode}`,
            );
          let log = "";
          // One provider.step at a time, so the host sees them in order.
          let steps: Promise<void> = Promise.resolve();
          const a: ResourceAcquisition<Infer<S>> = {
            type,
            owner: p.owner,
            config: config(p.config.data),
            mode,
            params: p.params,
            files: [...(p.files ?? [])],
            hostEnv: { ...(p.host_env ?? {}) },
            version: p.version ?? "",
            log: (text) => {
              log += text;
            },
            step: (doing) => {
              const call = p.call;
              if (call === undefined) return;
              steps = steps.then(async () => {
                try {
                  await ctx.host.call(
                    "provider.step",
                    { type, call, step: doing },
                    t.any(),
                    ctx.signal,
                  );
                } catch {
                  // What the host shows meanwhile is no reason to fail.
                }
              });
            },
          };
          if (p.call !== undefined) a.status = ownerStatus(ctx, p.call);
          // Only a type declared with sites is given one, as the host gives it.
          if (p.site !== undefined && spec.needsSite !== undefined)
            a.site = site(ctx, type, p.site.id, p.site.call);
          let out: ResourceResult;
          try {
            out = { resource: resourceOut(await spec.acquire(a, ctx)) };
          } catch (err) {
            if (!(err instanceof ResourceSetupError)) throw err;
            out = { resource: resourceOut(err.resource), setup_failed: true };
          }
          await steps;
          if (log !== "") out.log = log;
          return out;
        }
        case "provider.lookup": {
          const p = params(ProviderLookupParams, raw);
          return {
            resource: resourceOut(await spec.lookup(p.owner, p.ref, ctx)),
          };
        }
        case "provider.refresh": {
          if (spec.refresh === undefined) break;
          const p = params(ProviderRefreshParams, raw);
          const r: ResourceRefresh<Infer<S>> = {
            type,
            owner: p.owner,
            config: config(p.config.data),
            hostEnv: { ...(p.host_env ?? {}) },
            ref: p.ref ?? "",
            look: p.look === true,
          };
          if (p.site !== undefined && spec.needsSite !== undefined)
            r.site = site(ctx, type, p.site.id, p.site.call);
          const v = await spec.refresh(r, ctx);
          return {
            ...(v.snapshot ? { snapshot: v.snapshot } : {}),
            ...(v.latest ? { latest: v.latest } : {}),
            ...(v.next ? { next: v.next } : {}),
          };
        }
        case "provider.read": {
          if (spec.read === undefined) break;
          const p = params(ProviderReadParams, raw);
          const r: ResourceRead<Infer<S>> = {
            type,
            owner: p.owner,
            config: config(p.config.data),
            hostEnv: { ...(p.host_env ?? {}) },
            version: p.version,
            files: p.files ?? [],
          };
          if (p.site !== undefined && spec.needsSite !== undefined)
            r.site = site(ctx, type, p.site.id, p.site.call);
          return { files: await spec.read(r, ctx) };
        }
        case "provider.reconcile": {
          const p = params(ProviderReconcileParams, raw);
          return reportOut(
            await spec.reconcile(ownerStatus(ctx, p.reconcile), ctx),
          );
        }
        case "provider.sweep": {
          if (spec.sweep === undefined) break;
          const p = params(ProviderReconcileParams, raw);
          return sweepOut(await spec.sweep(ownerStatus(ctx, p.reconcile), ctx));
        }
        case "provider.unsaved": {
          if (spec.unsaved === undefined) break;
          const found = await spec.unsaved(ctx);
          return found.length > 0
            ? {
                resources: found.map((r) => ({
                  ref: r.ref,
                  ...(r.mode ? { mode: r.mode } : {}),
                  ...(r.path ? { path: r.path } : {}),
                  ...(r.site ? { site: r.site } : {}),
                  kept: r.kept,
                })),
              }
            : {};
        }
      }
      throw new ProtocolError(Code.MethodNotFound, `no such method ${method}`);
    },
  };
}

/**
 * A site as site.run reaches it: at the acquisition's site under call, or
 * (without one) a site the host resolves for the type.
 */
export function site(
  ctx: Context,
  type: string,
  id: string,
  call?: string,
): Site {
  return {
    id,
    run: async (cmd, signal) => {
      const stdin = cmd.stdin === undefined ? undefined : toBytes(cmd.stdin);
      const out = await ctx.host.call(
        "site.run",
        {
          type,
          ...(call ? { call } : {}),
          site: id,
          command: {
            argv: [...cmd.argv],
            ...(cmd.dir ? { dir: cmd.dir } : {}),
            ...(cmd.env?.length ? { env: [...cmd.env] } : {}),
            ...(stdin?.length ? { stdin: base64(stdin) } : {}),
            ...(cmd.timeoutMs
              ? { timeout_millis: Math.floor(cmd.timeoutMs) }
              : {}),
          },
        },
        SiteResult,
        signal ?? ctx.signal,
      );
      return {
        exitCode: out.exit_code,
        stdout: bytes(out.stdout),
        stderr: bytes(out.stderr),
        truncated: out.truncated === true,
      };
    },
  };
}

function ownerStatus(ctx: Context, reconcile: string): ResourceStatusFn {
  return async (owner) => {
    const s = await ctx.host.call(
      "provider.owner_status",
      { reconcile, owner },
      OwnerStatus,
      ctx.signal,
    );
    return {
      known: s.known,
      executionDone: s.execution_done,
      executionSucceeded: s.execution_succeeded,
      workDone: s.work_done,
      workSucceeded: s.work_succeeded,
      mounts: [...(s.mounts ?? [])],
      siteLeaving: s.site_leaving === true,
    };
  };
}

function resourceOut(r: ResourceOut): ResourceResult["resource"] {
  if (!isRecord(r) || typeof r.kind !== "string" || typeof r.ref !== "string")
    throw new Error("sdk: a resource needs a kind and a ref");
  return {
    kind: r.kind,
    ref: r.ref,
    ...(r.dir ? { dir: r.dir } : {}),
    ...(r.env && Object.keys(r.env).length > 0 ? { env: { ...r.env } } : {}),
    data: r.data ?? {},
    ...(r.summary ? { summary: r.summary } : {}),
    ...(r.sandbox ? { sandbox: r.sandbox } : {}),
    ...(r.site ? { site: r.site } : {}),
    ...(r.files && Object.keys(r.files).length > 0
      ? { files: { ...r.files } }
      : {}),
    ...(r.created ? { created: true } : {}),
    ...(r.remadeNote ? { remade_note: r.remadeNote } : {}),
    ...(r.snapshot ? { snapshot: r.snapshot } : {}),
    ...(r.latest ? { latest: r.latest } : {}),
  };
}

/** Go's zero time, which a lease report without a retention carries. */
const zeroTime = "0001-01-01T00:00:00Z";

function reportOut(r: ReconcileReport): ResourceReport {
  return {
    active: r.active,
    released: r.released,
    removed: r.removed,
    retained: r.retained,
    ...(r.attention?.length
      ? {
          attention: r.attention.map((a) => ({
            ref: a.ref,
            mode: a.mode,
            state: a.state,
            ...(a.code ? { code: a.code } : {}),
            retain_until: time(a.retainUntil),
          })),
        }
      : {}),
    ...(r.lost?.length
      ? {
          lost: r.lost.map((l) => ({
            owner: l.owner,
            ref: l.ref,
            mode: l.mode,
            site: l.site,
            reason: l.reason,
            ...(l.summary ? { summary: l.summary } : {}),
          })),
        }
      : {}),
    ...(r.gone?.length ? { gone: [...r.gone] } : {}),
    ...(r.failed ? { failed: true } : {}),
  };
}

function sweepOut(r: ResourceSweepReport): ResourceSweepReport {
  const spares = (in_: ResourceSpare[] | undefined) =>
    (in_ ?? []).map((s) => ({
      ref: s.ref,
      ...(s.mode ? { mode: s.mode } : {}),
      spare: s.spare,
      ...(s.kept ? { kept: s.kept } : {}),
    }));
  const removed = spares(r.removed);
  const kept = spares(r.kept);
  return {
    ...(removed.length > 0 ? { removed } : {}),
    ...(kept.length > 0 ? { kept } : {}),
  };
}

function time(t: Date | string | undefined): string {
  if (t === undefined || t === "") return zeroTime;
  if (t instanceof Date)
    return Number.isNaN(t.getTime()) ? zeroTime : t.toISOString();
  return t;
}

function bytes(b64: string | undefined): Uint8Array {
  return b64 === undefined
    ? new Uint8Array()
    : new Uint8Array(Buffer.from(b64, "base64"));
}
