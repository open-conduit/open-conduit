// Sign-ins: a person signs in to an outside service in their browser, for the
// extension to act with (extension.SignInProvider), as protocol/sdk serves
// signin.*. The host's API and CLI open the page start answers and hand
// complete what the browser came back with. Keep what a sign-in gave with
// Host.keepSecret, under the name it was started with: a config then selects
// it as stored:<name>, and the package runs while it keeps any.

import type { Caller, SignIn, SignInDecl, SignInStartResult } from "./wire.ts";
import type { Context } from "./extension.ts";
import type { ProbeArgSpec } from "./probe.ts";

/** A sign-in being started. */
export interface SignInRequest {
  /** The kind, by the name it was declared with. */
  kind: string;
  /** The stored secret to keep it under. One already kept is signed in to again. */
  name: string;
  args: Record<string, string>;
  /** The values of secrets an argument names, resolved by the host. */
  secrets: Record<string, string>;
  /** Where the service sends the browser back to. */
  redirect: string;
  caller: Caller;
}

/** The page a person signs in at. state is what comes back with them. */
export interface SignInPage {
  url: string;
  state: string;
  expiresAt: Date;
}

/**
 * How an extension's sign-ins are served (Extension.signIns). Throw
 * OperationError for a refusal the person should read: its code and message
 * reach the caller, so they hold no secret.
 */
export interface SignInSpec {
  /** The kinds it offers, by name. */
  kinds: Record<
    string,
    { summary: string; args?: Omit<ProbeArgSpec, "connection">[] }
  >;
  start: (r: SignInRequest, ctx: Context) => Promise<SignInPage>;
  /** query is the query string the browser came back with, as it was. */
  complete: (name: string, query: string, ctx: Context) => Promise<SignIn>;
  /** Every sign-in the extension keeps. It asks no service. */
  list: (ctx: Context) => Promise<SignIn[]>;
  /** Revokes one where the service allows it, and drops its secret either way. */
  forget: (name: string, ctx: Context) => Promise<void>;
}

const kindName = /^[a-z][a-z0-9-]{0,62}$/;

/** @internal */
export function signInDecls(spec: SignInSpec): SignInDecl[] {
  const kinds = Object.entries(spec.kinds);
  if (kinds.length === 0) throw new Error("sdk: signIns declares no kind");
  return kinds.map(([name, k]) => {
    if (!kindName.test(name))
      throw new Error(
        `sdk: sign-in ${name} must be a lower-case name of letters, digits and dashes`,
      );
    if (k.summary.trim() === "")
      throw new Error(`sdk: sign-in ${name} needs a summary`);
    const names = new Set<string>();
    for (const a of k.args ?? []) {
      if (a.name === "" || names.has(a.name))
        throw new Error(
          `sdk: sign-in ${name}: argument "${a.name}" is empty or repeats`,
        );
      names.add(a.name);
    }
    return {
      name,
      summary: k.summary,
      ...(k.args?.length
        ? {
            args: k.args.map((a) => ({
              name: a.name,
              ...(a.summary ? { summary: a.summary } : {}),
              ...(a.required ? { required: true } : {}),
            })),
          }
        : {}),
    };
  });
}

/** @internal */
export function signInPage(p: SignInPage): SignInStartResult {
  return {
    url: p.url,
    state: p.state,
    expires_at: p.expiresAt.toISOString(),
  };
}
