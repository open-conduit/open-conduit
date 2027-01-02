// Credential verifiers: credential.verify and validate (kind verifier) as
// protocol/sdk serves sdk.Extension.Verifiers, over the test host. The
// verifier cases mirror conformance.VerifierCases, which the example
// package passes against a real host (integration TestTSJWKSVerifier);
// here they hold the SDK's side, with verifiers that ignore expiry, trust
// any signature or rename the subject as the negative controls.

import assert from "node:assert/strict";
import { generateKeyPairSync, sign, verify, type KeyObject } from "node:crypto";
import { test } from "node:test";
import { ConfigError, CredentialRefusal, ProtocolError } from "./errors.ts";
import { extension } from "./extension.ts";
import { t } from "./schema.ts";
import { testHost, type TestCredentialVerifier } from "./testing.ts";

const type = "acme-idp";

interface Claims {
  sub: string;
  groups?: string[];
  /** Seconds since the epoch. */
  exp: number;
}

const b64 = (b: Buffer | string) => Buffer.from(b).toString("base64url");

/**
 * A reference verifier: a credential is its claims as JSON and an Ed25519
 * signature over them, each base64url, and the issuer config names the
 * public key as a JWK's x. lax ignores expiry, trusting the signature, and
 * renaming answers a subject of its own.
 */
function reference(
  now: () => Date,
  o: { lax?: boolean; trusting?: boolean; renaming?: boolean } = {},
) {
  return extension("acme", { version: "0.1.0" }).verifier(type, {
    config: t.object({ x: t.string() }),
    fields: [
      { name: "x", help: "the issuer's Ed25519 public key", required: true },
    ],
    validate: ({ x }) => {
      if (Buffer.from(x, "base64url").length !== 32)
        throw new ConfigError("/x", "invalid", "not an Ed25519 key");
    },
    verify: ({ config, token }) => {
      const [body, sig, extra] = token.split(".");
      if (body === undefined || sig === undefined || extra !== undefined)
        throw new CredentialRefusal("not a credential");
      const key = {
        key: { kty: "OKP", crv: "Ed25519", x: config.x },
        format: "jwk" as const,
      };
      if (
        !o.trusting &&
        !verify(null, Buffer.from(body), key, Buffer.from(sig, "base64url"))
      )
        throw new CredentialRefusal("bad signature");
      let claims: Claims;
      try {
        claims = JSON.parse(
          Buffer.from(body, "base64url").toString(),
        ) as Claims;
      } catch {
        throw new CredentialRefusal("not a credential");
      }
      const expiresAt = new Date(claims.exp * 1000);
      if (!o.lax && now() >= expiresAt) throw new CredentialRefusal("expired");
      return {
        subject: o.renaming ? "root" : claims.sub,
        ...(claims.groups ? { groups: claims.groups } : {}),
        expiresAt,
      };
    },
  });
}

/** The fake identity provider the reference verifier's config trusts: what it signs, and forgeries under another key. */
class Issuer {
  readonly now = new Date("2030-03-17T12:00:00Z");
  readonly #key: KeyObject;
  readonly #forgery: KeyObject;
  readonly config: { x: string };
  constructor() {
    const { privateKey, publicKey } = generateKeyPairSync("ed25519");
    this.#key = privateKey;
    this.#forgery = generateKeyPairSync("ed25519").privateKey;
    this.config = { x: publicKey.export({ format: "jwk" }).x! };
  }
  #signWith(
    key: KeyObject,
    c: { subject: string; groups?: string[]; expiresInSec: number },
  ) {
    const claims: Claims = {
      sub: c.subject,
      ...(c.groups ? { groups: c.groups } : {}),
      exp: Math.floor(this.now.getTime() / 1000) + c.expiresInSec,
    };
    const body = b64(JSON.stringify(claims));
    return `${body}.${b64(sign(null, Buffer.from(body), key))}`;
  }
  sign(c: { subject: string; groups?: string[]; expiresInSec: number }) {
    return this.#signWith(this.#key, c);
  }
  forge(c: { subject: string; groups?: string[]; expiresInSec: number }) {
    return this.#signWith(this.#forgery, c);
  }
}

async function served(
  tc: { after: (fn: () => void) => void },
  o: Parameters<typeof reference>[1] = {},
): Promise<{ v: TestCredentialVerifier; iss: Issuer }> {
  const iss = new Issuer();
  const host = await testHost(reference(() => iss.now, o));
  tc.after(() => host.close());
  return { v: host.credentialVerifier(type, { config: iss.config }), iss };
}

const refused = (e: unknown) => e instanceof CredentialRefusal;
const alice = {
  subject: "alice",
  groups: ["platform", "staff"],
  expiresInSec: 3600,
};
const maxLeewayMs = 5 * 60 * 1000;

// conformance.VerifierCases, case for case.
const verifierCases: Record<
  string,
  (v: TestCredentialVerifier, iss: Issuer) => Promise<void>
> = {
  async accepts_signed(v, iss) {
    const got = await v.verify(iss.sign(alice));
    assert.equal(got.subject, alice.subject);
    assert.deepEqual(got.groups, alice.groups);
    assert.ok(got.expiresAt > iss.now, "verified until before now");
    assert.ok(
      got.expiresAt.getTime() <=
        iss.now.getTime() + alice.expiresInSec * 1000 + maxLeewayMs,
      "verified past the credential's own expiry",
    );
  },
  async refuses_expired(v, iss) {
    await assert.rejects(
      v.verify(iss.sign({ subject: "alice", expiresInSec: -3600 })),
      refused,
    );
  },
  async refuses_forged(v, iss) {
    await assert.rejects(v.verify(iss.forge(alice)), refused);
  },
  async refuses_not_a_credential(v) {
    for (const token of ["", "not-a-credential"])
      await assert.rejects(v.verify(token), refused);
  },
};

for (const [name, run] of Object.entries(verifierCases))
  test(`verifier case ${name}`, async (tc) => {
    const { v, iss } = await served(tc);
    await run(v, iss);
  });

for (const [mode, fails] of [
  ["lax", "refuses_expired"],
  ["trusting", "refuses_forged"],
  ["renaming", "accepts_signed"],
] as const)
  test(`a ${mode} verifier fails ${fails}, and only that`, async (tc) => {
    const failed: string[] = [];
    for (const [name, run] of Object.entries(verifierCases)) {
      const { v, iss } = await served(tc, { [mode]: true });
      try {
        await run(v, iss);
      } catch {
        failed.push(name);
      }
    }
    assert.deepEqual(failed, [fails]);
  });

test("a verifier is declared with its config's fields", () => {
  assert.deepEqual(reference(() => new Date()).manifest.provides.verifiers, [
    {
      type,
      fields: [
        { name: "x", help: "the issuer's Ed25519 public key", required: true },
      ],
    },
  ]);
  assert.throws(() =>
    reference(() => new Date()).verifier(type, {
      verify: () => ({ subject: "a", expiresAt: new Date() }),
    }),
  );
});

test("validate verifier checks the issuer config's schema and its own rules", async (tc) => {
  const iss = new Issuer();
  const host = await testHost(reference(() => iss.now));
  tc.after(() => host.close());
  await host.validate("verifier", type, iss.config);
  await assert.rejects(
    host.validate("verifier", type, {}),
    (e) => e instanceof ProtocolError && e.code === "invalid",
  );
  await assert.rejects(
    host.validate("verifier", type, { x: "c2hvcnQ" }),
    (e) => e instanceof ProtocolError && e.diagnostics[0]?.path === "/x",
  );
});

test("a refusal or failure crosses with a fixed message, never the credential or the reason", async (tc) => {
  const token = "secret-credential-text";
  const ext = extension("acme", { version: "0.1.0" })
    .verifier("refusing", {
      verify: ({ token }) => {
        throw new CredentialRefusal(`refused ${token}`);
      },
    })
    .verifier("failing", {
      verify: ({ token }) => {
        throw new Error(`idp down while checking ${token}`);
      },
    })
    .verifier("undated", {
      verify: () => ({ subject: "alice", expiresAt: new Date("nonsense") }),
    });
  const host = await testHost(ext);
  tc.after(() => host.close());
  for (const [typ, code] of [
    ["refusing", "unauthorized"],
    ["failing", "internal"],
    ["undated", "internal"],
  ] as const)
    await assert.rejects(host.verify(typ, token), (e) => {
      assert.ok(e instanceof ProtocolError);
      assert.equal(e.code, code);
      assert.ok(
        !e.detail.includes(token),
        `${typ} leaked the credential: ${e.detail}`,
      );
      assert.ok(
        !e.detail.includes("idp down"),
        `${typ} leaked the reason: ${e.detail}`,
      );
      return true;
    });
  await assert.rejects(
    host.verify("unknown", token),
    (e) => e instanceof ProtocolError && e.code === "method_not_found",
  );
});

test("the verifier sees the issuer's ID and config, and its answer crosses as RFC 3339", async (tc) => {
  let seen: unknown;
  const ext = extension("acme", { version: "0.1.0" }).verifier(type, {
    verify: (c) => {
      seen = c;
      return {
        subject: "alice",
        name: "Alice Jones",
        expiresAt: new Date("2030-03-17T13:00:00.250Z"),
      };
    },
  });
  const host = await testHost(ext);
  tc.after(() => host.close());
  const out = await host.verify(type, "tok", {
    issuer: "corp",
    config: { audience: "oc" },
  });
  assert.deepEqual(seen, {
    type,
    issuer: "corp",
    config: { audience: "oc" },
    token: "tok",
  });
  assert.deepEqual(out, {
    subject: "alice",
    name: "Alice Jones",
    expires_at: "2030-03-17T13:00:00.250Z",
  });
});
