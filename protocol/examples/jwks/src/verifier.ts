// An extension that provides a credential verifier type, jwks: an admin
// trusts an identity provider as an issuer of the type (open-conduit auth
// issuer set ID --type jwks --config …), and the host asks the package
// about each bearer credential it didn't issue itself. A credential is an
// EdDSA (Ed25519) JSON Web Token, signed by a key the issuer publishes as a
// JWKS at jwks_url, or that the config gives inline as keys.
//
// The package only verifies: the signature, the issuer, the audience and
// the token's validity window. The host decides what the subject may do,
// from the issuer's group table, and stops accepting the token at the
// expiry the package reports. A pattern to start a real verifier from;
// extensions/oidc is the full OpenID Connect one in Go.

import { createPublicKey, verify as verifySignature } from "node:crypto";
import {
  ConfigError,
  CredentialRefusal,
  extension,
  type Infer,
  t,
} from "@open-conduit/sdk";

/** The issuer config, as an admin gives it. */
const Config = t.object({
  issuer: t.string(),
  audience: t.string(),
  jwks_url: t.optional(t.string()),
  keys: t.optional(t.object({ keys: t.array(t.any()) })),
});
type Config = Infer<typeof Config>;

/** How far exp and nbf may be off, for clock skew. */
export const leewayMs = 30_000;
/** How long fetched keys are used before they are fetched again. */
const keysFreshMs = 10 * 60_000;
/** How long one fetch of the issuer's keys may take. */
const fetchTimeoutMs = 3_000;
/** How soon after a fetch a token with an unknown key ID may fetch again. */
const refetchAfterMs = 30_000;

/**
 * How the verifier misbehaves, for the negative controls in fixtures.ts:
 * lax ignores the token's validity window, trusting its signature.
 */
export interface Defects {
  lax?: boolean;
  trusting?: boolean;
  /** The manifest's command, which carries a fixture's mode (default jwks-extension). */
  command?: string[];
}

export interface Options {
  /** The clock (Date.now when unset). */
  now?: () => number;
  /** Given each refresh of the keys started behind a request, so a test can await it rather than a timer. */
  onRefresh?: (done: Promise<void>) => void;
}

interface Jwk {
  kty?: string;
  crv?: string;
  x?: string;
  kid?: string;
  use?: string;
}

function checkURL(raw: string): string | undefined {
  let u: URL;
  try {
    u = new URL(raw);
  } catch {
    return "is not a URL";
  }
  if (u.username !== "" || u.password !== "") return "carries credentials";
  const loopback = ["localhost", "127.0.0.1", "[::1]"].includes(u.hostname);
  if (u.protocol !== "https:" && !(u.protocol === "http:" && loopback))
    return "must be https (http only to a loopback address)";
  return undefined;
}

function validate(c: Config): void {
  const issuer = checkURL(c.issuer);
  if (issuer !== undefined)
    throw new ConfigError("/issuer", "invalid", `the issuer ${issuer}`);
  if (c.audience === "")
    throw new ConfigError("/audience", "required", "an audience is required");
  if ((c.jwks_url === undefined) === (c.keys === undefined))
    throw new ConfigError(
      "/jwks_url",
      "invalid",
      "give either jwks_url or keys, not both or neither",
    );
  if (c.jwks_url !== undefined) {
    const bad = checkURL(c.jwks_url);
    if (bad !== undefined)
      throw new ConfigError("/jwks_url", "invalid", `jwks_url ${bad}`);
  }
  if (c.keys !== undefined && edKeys(c.keys.keys).length === 0)
    throw new ConfigError(
      "/keys",
      "invalid",
      "keys holds no Ed25519 signing key",
    );
}

/** The Ed25519 signing keys of a JWKS's keys, skipping any other kind. */
function edKeys(keys: unknown[]): Jwk[] {
  return keys.filter(
    (k): k is Jwk =>
      typeof k === "object" &&
      k !== null &&
      (k as Jwk).kty === "OKP" &&
      (k as Jwk).crv === "Ed25519" &&
      typeof (k as Jwk).x === "string" &&
      ((k as Jwk).use === undefined || (k as Jwk).use === "sig"),
  );
}

function decode(segment: string): unknown {
  try {
    return JSON.parse(Buffer.from(segment, "base64url").toString("utf8"));
  } catch {
    throw new CredentialRefusal("not a JSON Web Token");
  }
}

function seconds(v: unknown): number | undefined {
  return typeof v === "number" && Number.isFinite(v) ? v * 1000 : undefined;
}

export function build(defects: Defects = {}, o: Options = {}) {
  const now = o.now ?? Date.now;
  // By JWKS URL: the keys last fetched, and when a fetch last succeeded
  // and was last tried. A verifier must not call the network per request.
  const cache = new Map<
    string,
    { keys: Jwk[]; fetchedAt: number; triedAt: number }
  >();

  const fetchKeys = async (url: string, signal?: AbortSignal) => {
    // Well inside the host's 5 second budget for a credential.verify.
    const timeout = AbortSignal.timeout(fetchTimeoutMs);
    const res = await fetch(url, {
      signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
      redirect: "error",
    });
    if (!res.ok) throw new Error(`jwks: ${res.status}`);
    const body = (await res.json()) as { keys?: unknown };
    if (!Array.isArray(body.keys)) throw new Error("jwks: no keys");
    return edKeys(body.keys);
  };

  /** The issuer's keys that may have signed a token with kid. */
  const keysFor = async (
    c: Config,
    kid: string | undefined,
    signal: AbortSignal,
  ): Promise<Jwk[]> => {
    const match = (keys: Jwk[]) =>
      keys.filter((k) => kid === undefined || k.kid === kid);
    if (c.keys !== undefined) return match(edKeys(c.keys.keys));
    const url = c.jwks_url!;
    const at = now();
    const held = cache.get(url);
    const refresh = async (signal?: AbortSignal) => {
      const keys = await fetchKeys(url, signal);
      cache.set(url, { keys, fetchedAt: at, triedAt: at });
    };
    if (held === undefined) {
      // Nothing cached: fail closed until a fetch succeeds.
      try {
        await refresh(signal);
      } catch {
        throw new CredentialRefusal("the issuer's keys are unavailable");
      }
      return match(cache.get(url)!.keys);
    }
    // Every fetch, for stale keys or a key ID the cached set doesn't have
    // (a rotation), waits refetchAfterMs after the last try, as
    // extensions/oidc does: an outage, or forged key IDs, can't make the
    // package call the issuer on every request.
    const stale = at - held.fetchedAt >= keysFreshMs;
    const usable = match(held.keys);
    const due = at - held.triedAt >= refetchAfterMs;
    if ((stale || usable.length === 0) && due) {
      held.triedAt = at;
      if (usable.length > 0) {
        // The cached keys still verify this token: refresh behind it, so a
        // slow or hanging issuer never holds up a credential it can check.
        const done = refresh().catch(() => {});
        o.onRefresh?.(done);
        return usable;
      }
      try {
        await refresh(signal);
      } catch {
        // Keep the keys it has; this token's key ID isn't among them.
      }
    }
    return match(cache.get(url)!.keys);
  };

  return extension("jwks", {
    version: "0.1.0",
    ...(defects.command ? { command: defects.command } : {}),
    summary:
      "Example TypeScript extension: verifies EdDSA JSON Web Tokens against the keys an identity provider publishes.",
  }).verifier("jwks", {
    config: Config,
    fields: [
      {
        name: "issuer",
        help: "the identity provider's issuer URL; a token's iss must be exactly this",
        required: true,
      },
      {
        name: "audience",
        help: "the audience tokens must be issued for",
        required: true,
      },
      {
        name: "jwks_url",
        help: "where the issuer publishes its signing keys, as a JWKS",
      },
      {
        name: "keys",
        help: "signing keys given inline, as a JWKS object, instead of jwks_url",
      },
    ],
    validate,
    verify: async ({ config, token }, ctx) => {
      const parts = token.split(".");
      if (parts.length !== 3)
        throw new CredentialRefusal("not a JSON Web Token");
      const [h, p, s] = parts as [string, string, string];
      const header = decode(h) as { alg?: unknown; kid?: unknown } | null;
      // Only EdDSA: never none, and never a shared-secret algorithm a
      // public key could be passed off as.
      if (header?.alg !== "EdDSA")
        throw new CredentialRefusal("not an EdDSA token");
      const kid = typeof header.kid === "string" ? header.kid : undefined;
      if (!defects.trusting) {
        const keys = await keysFor(config, kid, ctx.signal);
        const signed = Buffer.from(`${h}.${p}`);
        const sig = Buffer.from(s, "base64url");
        const ok = keys.some((k) => {
          try {
            const key = createPublicKey({
              key: { kty: "OKP", crv: "Ed25519", x: k.x! },
              format: "jwk",
            });
            return verifySignature(null, signed, key, sig);
          } catch {
            return false;
          }
        });
        if (!ok) throw new CredentialRefusal("no issuer key signed the token");
      }
      const claims = decode(p) as Record<string, unknown> | null;
      if (claims === null || typeof claims !== "object")
        throw new CredentialRefusal("the token carries no claims");
      if (claims.iss !== config.issuer)
        throw new CredentialRefusal("the token is not from this issuer");
      const aud = claims.aud;
      if (!(
        aud === config.audience ||
        (Array.isArray(aud) && aud.includes(config.audience))
      ))
        throw new CredentialRefusal("the token is not for this audience");
      const exp = seconds(claims.exp);
      if (exp === undefined)
        throw new CredentialRefusal("the token has no expiry");
      const at = now();
      if (!defects.lax) {
        if (at >= exp + leewayMs)
          throw new CredentialRefusal("the token has expired");
        const nbf = claims.nbf === undefined ? undefined : seconds(claims.nbf);
        if (
          claims.nbf !== undefined &&
          (nbf === undefined || at + leewayMs < nbf)
        )
          throw new CredentialRefusal("the token is not valid yet");
      }
      const subject = claims.sub;
      if (typeof subject !== "string" || subject === "")
        throw new CredentialRefusal("the token names no subject");
      const groups = Array.isArray(claims.groups)
        ? claims.groups.filter((g): g is string => typeof g === "string")
        : typeof claims.groups === "string"
          ? [claims.groups]
          : [];
      // The host stops accepting the token at expiresAt; with the leeway,
      // that is when this package would start refusing it.
      return { subject, groups, expiresAt: new Date(exp + leewayMs) };
    },
  });
}
