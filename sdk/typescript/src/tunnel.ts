// Tunnel providers: tunnel.run and validate (kind tunnel), as protocol/sdk
// serves sdk.Extension.Tunnels (protocol/sdk/surfaces.go). The host owns
// its webhook listener and decides what it serves; a tunnel provider
// exposes that listener's address at a public URL for as long as the host
// holds tunnel.run open, reporting each URL through tunnel.url, and stops
// when the host cancels the call.

import { Code, ConfigError, ProtocolError } from "./errors.ts";
import type { Context } from "./extension.ts";
import { type Infer, type Type, diagnose, matches, t } from "./schema.ts";
import { type FieldDecl, TunnelRunParams } from "./wire.ts";

/** One run of a tunnel (extension.TunnelRun). */
export interface TunnelRunRequest<C> {
  type: string;
  /** The webhook listener's local address (host:port): forward to it and nothing else. */
  addr: string;
  /** The operator's tunnel config (settings.webhooks.tunnel.config), decoded by the provider's schema. */
  config: C;
}

/**
 * Reports the tunnel's public URL as it changes, and "" while it is down.
 * Calls reach the host one at a time, in order; the host refuses a URL
 * checkPublicURL refuses, and the promise resolves either way.
 */
export type PublishFn = (url: string) => Promise<void>;

/**
 * A tunnel config the provider can't run with (extension.ErrTunnelConfig):
 * the host doesn't start the run again until the config changes. Its
 * message is what the operator reads, so it never quotes the config.
 */
export class TunnelConfigError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "TunnelConfigError";
  }
}

/**
 * Whether u can be where webhooks point (extension.CheckPublicURL): an
 * http(s) URL with a host and no credentials. The host takes no other.
 */
export function checkPublicURL(u: string): boolean {
  let p: URL;
  try {
    p = new URL(u);
  } catch {
    return false;
  }
  return (
    (p.protocol === "https:" || p.protocol === "http:") &&
    p.host !== "" &&
    p.username === "" &&
    p.password === ""
  );
}

/**
 * A tunnel provider type (extension.TunnelProvider), which
 * settings.webhooks.tunnel names: it exposes the host's webhook listener
 * at a public URL.
 *
 * run keeps the tunnel to r.addr up until ctx.signal aborts, publishing
 * each public URL as it changes and "" while the tunnel is down, then
 * returns. Throw when the tunnel can't be kept up: the host publishes no
 * URL, records the failure and starts run again after a growing wait,
 * except after a TunnelConfigError. Returning before the signal aborts is
 * the tunnel going down too.
 */
export interface TunnelProviderSpec<S extends Type<unknown>> {
  /** The tunnel config's schema: validate (kind tunnel) refuses a config it doesn't match. */
  config?: S;
  /** The tunnel config's fields, for adapters and the config editor (manifest tunnels[].fields). */
  fields?: FieldDecl[];
  /**
   * Checks the schema can't express; throw to refuse the config. A
   * ConfigError says which field is wrong and why; anything else thrown is
   * reported only as invalid.
   */
  validate?: (config: Infer<S>) => void | Promise<void>;
  run: (
    r: TunnelRunRequest<Infer<S>>,
    publish: PublishFn,
    ctx: Context,
  ) => void | Promise<void>;
}

/** @internal */
export interface TunnelHandler {
  validate: (config: unknown) => Promise<void>;
  run: (raw: unknown, ctx: Context) => Promise<unknown>;
}

/** @internal */
export function tunnelHandler<S extends Type<unknown>>(
  type: string,
  spec: TunnelProviderSpec<S>,
  params: <T extends Type<unknown>>(schema: T, raw: unknown) => Infer<T>,
): TunnelHandler {
  const schema = spec.config;
  return {
    validate: async (raw) => {
      const c = raw ?? {};
      if (schema !== undefined && !matches(schema, c)) {
        const diagnostics = diagnose(schema, c);
        if (diagnostics.length > 0) throw new ConfigError(diagnostics);
        throw new ProtocolError(Code.Invalid, "invalid tunnel config");
      }
      try {
        await spec.validate?.(c as Infer<S>);
      } catch (err) {
        if (err instanceof ConfigError) throw err;
        throw new ProtocolError(Code.Invalid, "invalid tunnel config");
      }
    },
    run: async (raw, ctx) => {
      const p = params(TunnelRunParams, raw);
      const c = p.config.data ?? {};
      // A config that no longer matches (a package upgrade changed the
      // schema) can't run until the operator changes it.
      if (schema !== undefined && !matches(schema, c))
        throw new ProtocolError(
          Code.Invalid,
          "the tunnel config doesn't match the provider's",
        );
      // One tunnel.url at a time, each answered before the next, so the
      // host sees the URLs in the order the provider published them.
      let last: Promise<void> = Promise.resolve();
      const publish: PublishFn = (url) => {
        last = last.then(async () => {
          try {
            await ctx.host.call(
              "tunnel.url",
              { run: p.run, url },
              t.any(),
              ctx.signal,
            );
          } catch (err) {
            if (!ctx.signal.aborted)
              process.stderr.write(
                `open-conduit sdk: tunnel ${type}: the host refused a URL: ${err instanceof Error ? err.message : String(err)}\n`,
              );
          }
        });
        return last;
      };
      try {
        await spec.run(
          { type, addr: p.addr, config: c as Infer<S> },
          publish,
          ctx,
        );
      } catch (err) {
        if (err instanceof TunnelConfigError)
          throw new ProtocolError(Code.Invalid, err.message);
        throw err;
      }
      await last;
      return {};
    },
  };
}
