// Unit tests: the verifier served in-process on the SDK's test host,
// against a fake identity provider on a loopback port that publishes its
// keys and counts the fetches; never a real provider, and the clock is the
// test's own. Integration TestTSJWKSVerifier runs the shared conformance
// cases against the packaged binary under a real host, and `make certify`
// certifies it.

import assert from "node:assert/strict";
import { generateKeyPairSync, sign, type KeyObject } from "node:crypto";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { test } from "node:test";
import { CredentialRefusal, ProtocolError } from "@open-conduit/sdk";
import { testHost } from "@open-conduit/sdk/testing";
import { build, leewayMs } from "./verifier.ts";

const b64 = (s: Buffer | string) => Buffer.from(s).toString("base64url");
const start = Date.parse("2030-03-17T12:00:00Z");

type TC = { after: (fn: () => void) => void };

/** A fake identity provider: an Ed25519 key per key ID, published as a JWKS. */
async function idp(tc: TC) {
  const keys = new Map<string, KeyObject>();
  const published = new Set<string>();
  let fetches = 0;
  let requests = 0;
  let down = false;
  let hanging = false;
  const hung: (() => void)[] = [];
  const srv = createServer((req, res) => {
    requests++;
    if (hanging) {
      // Never answers until the test ends.
      hung.push(() => res.destroy());
      return;
    }
    if (req.url !== "/keys" || down) {
      res.writeHead(down ? 503 : 404).end();
      return;
    }
    fetches++;
    const jwks = [...published].map((kid) => ({
      ...keys.get(kid)!.export({ format: "jwk" }),
      kid,
      use: "sig",
    }));
    res.writeHead(200, { "content-type": "application/json" });
    res.end(JSON.stringify({ keys: jwks }));
  });
  await new Promise<void>((r) => srv.listen(0, "127.0.0.1", r));
  tc.after(() => {
    for (const end of hung) end();
    srv.close();
  });
  const base = `http://127.0.0.1:${(srv.address() as AddressInfo).port}`;
  const privates = new Map<string, KeyObject>();
  const addKey = (kid: string, publish = true) => {
    const { privateKey, publicKey } = generateKeyPairSync("ed25519");
    keys.set(kid, publicKey);
    privates.set(kid, privateKey);
    if (publish) published.add(kid);
  };
  return {
    issuer: `${base}/`,
    jwksUrl: `${base}/keys`,
    addKey,
    unpublish: (kid: string) => published.delete(kid),
    setDown: (v: boolean) => (down = v),
    setHanging: (v: boolean) => (hanging = v),
    fetches: () => fetches,
    /** Every request for the keys, answered or not. */
    requests: () => requests,
    publicJwk: (kid: string) => ({
      ...keys.get(kid)!.export({ format: "jwk" }),
      kid,
    }),
    token(
      kid: string,
      claims: Record<string, unknown>,
      header: Record<string, unknown> = { alg: "EdDSA", kid },
    ) {
      const signed = `${b64(JSON.stringify(header))}.${b64(JSON.stringify(claims))}`;
      return `${signed}.${b64(sign(null, Buffer.from(signed), privates.get(kid)!))}`;
    },
  };
}

async function setup(tc: TC) {
  const p = await idp(tc);
  p.addKey("k1");
  let now = start;
  // The refreshes the verifier started behind a request, to await.
  let refreshes: Promise<void>[] = [];
  const host = await testHost(
    build({}, { now: () => now, onRefresh: (d) => refreshes.push(d) }),
  );
  tc.after(() => host.close());
  const config = {
    issuer: p.issuer,
    audience: "open-conduit",
    jwks_url: p.jwksUrl,
  };
  const claims = (extra: Record<string, unknown> = {}) => ({
    iss: p.issuer,
    aud: "open-conduit",
    sub: "alice",
    groups: ["platform", "staff"],
    exp: start / 1000 + 3600,
    ...extra,
  });
  return {
    p,
    host,
    config,
    claims,
    v: host.credentialVerifier("jwks", { issuer: "corp", config }),
    advance: (ms: number) => (now += ms),
    /** Waits for every refresh started so far; reports how many there were. */
    settle: async () => {
      const n = refreshes.length;
      await Promise.all(refreshes);
      refreshes = [];
      return n;
    },
    /** How many refreshes have started, without waiting for them. */
    started: () => refreshes.length,
  };
}

const refused = (e: unknown) => e instanceof CredentialRefusal;

test("jwks is declared as a credential verifier with its config's fields", () => {
  const decl = build().manifest.provides.verifiers;
  assert.equal(decl?.length, 1);
  assert.equal(decl[0]!.type, "jwks");
  assert.deepEqual(
    decl[0]!.fields?.map((f) => f.name),
    ["issuer", "audience", "jwks_url", "keys"],
  );
});

test("a token the issuer signed names its subject and groups until its expiry and the leeway", async (tc) => {
  const { p, v, claims } = await setup(tc);
  const got = await v.verify(p.token("k1", claims()));
  assert.deepEqual(got, {
    subject: "alice",
    groups: ["platform", "staff"],
    expiresAt: new Date(start + 3600_000 + leewayMs),
  });
  // aud may be a list, and groups a single string.
  const one = await v.verify(
    p.token("k1", claims({ aud: ["other", "open-conduit"], groups: "admins" })),
  );
  assert.deepEqual(one.groups, ["admins"]);
});

test("every way a token can be wrong is refused", async (tc) => {
  const { p, v, claims } = await setup(tc);
  p.addKey("unpublished", false);
  const signed = p.token("k1", claims());
  const [h, c] = signed.split(".");
  const cases: Record<string, string> = {
    "not a token": "not-a-credential",
    empty: "",
    "alg none": `${b64(JSON.stringify({ alg: "none" }))}.${c}.`,
    HS256: `${b64(JSON.stringify({ alg: "HS256", kid: "k1" }))}.${c}.c2ln`,
    "another key": p.token("unpublished", claims(), {
      alg: "EdDSA",
      kid: "k1",
    }),
    "an unknown key ID": p.token("unpublished", claims()),
    "claims altered": `${h}.${b64(JSON.stringify(claims({ sub: "root" })))}.${signed.split(".")[2]}`,
    "another issuer": p.token(
      "k1",
      claims({ iss: "https://elsewhere.example/" }),
    ),
    "another audience": p.token("k1", claims({ aud: "other" })),
    expired: p.token("k1", claims({ exp: start / 1000 - 3600 })),
    "no expiry": p.token("k1", claims({ exp: undefined })),
    "not valid yet": p.token("k1", claims({ nbf: start / 1000 + 600 })),
    "no subject": p.token("k1", claims({ sub: "" })),
  };
  for (const [name, token] of Object.entries(cases))
    await assert.rejects(v.verify(token), refused, name);
});

test("keys are fetched once, again when a new key ID appears, and not for every forgery", async (tc) => {
  const { p, v, claims, advance } = await setup(tc);
  await v.verify(p.token("k1", claims()));
  await v.verify(p.token("k1", claims()));
  assert.equal(p.fetches(), 1);
  // A rotation: the new key is fetched once the refetch window has passed.
  p.addKey("k2");
  advance(31_000);
  await v.verify(p.token("k2", claims()));
  assert.equal(p.fetches(), 2);
  // Unknown key IDs within the window don't fetch again.
  p.addKey("x", false);
  for (let i = 0; i < 5; i++)
    await assert.rejects(v.verify(p.token("x", claims())), refused);
  assert.equal(p.fetches(), 2);
});

test("an issuer that is down refuses until its keys are fetched", async (tc) => {
  const { p, v, claims } = await setup(tc);
  p.setDown(true);
  await assert.rejects(v.verify(p.token("k1", claims())), refused);
  p.setDown(false);
  await v.verify(p.token("k1", claims()));
});

test("stale keys keep verifying while the issuer is down, with at most one fetch per window", async (tc) => {
  const { p, v, claims, advance, settle } = await setup(tc);
  await v.verify(p.token("k1", claims()));
  p.setDown(true);
  advance(11 * 60_000);
  const exp = start / 1000 + 7200;
  for (let i = 0; i < 5; i++) await v.verify(p.token("k1", claims({ exp })));
  await settle();
  assert.equal(p.requests(), 2, "one fetch, then one refresh in the window");
  advance(31_000);
  for (let i = 0; i < 5; i++) await v.verify(p.token("k1", claims({ exp })));
  await settle();
  assert.equal(p.requests(), 3);
  // Once the issuer is back, the next window's refresh takes.
  p.setDown(false);
  advance(31_000);
  await v.verify(p.token("k1", claims({ exp })));
  await settle();
  assert.equal(p.fetches(), 2);
});

test("a hanging issuer never holds up a credential the cached keys verify", async (tc) => {
  const { p, v, claims, advance, started } = await setup(tc);
  await v.verify(p.token("k1", claims()));
  p.setHanging(true);
  advance(11 * 60_000);
  const exp = start / 1000 + 7200;
  const began = performance.now();
  for (let i = 0; i < 3; i++) await v.verify(p.token("k1", claims({ exp })));
  assert.ok(
    performance.now() - began < 1000,
    "verification waited on the issuer",
  );
  assert.equal(started(), 1, "one refresh behind the requests, not one each");
});

test("inline keys verify without a fetch", async (tc) => {
  const { p, host, claims } = await setup(tc);
  const v = host.credentialVerifier("jwks", {
    config: {
      issuer: p.issuer,
      audience: "open-conduit",
      keys: { keys: [p.publicJwk("k1")] },
    },
  });
  assert.equal((await v.verify(p.token("k1", claims()))).subject, "alice");
  assert.equal(p.fetches(), 0);
});

test("validate verifier refuses a config that can't be trusted", async (tc) => {
  const { host, config } = await setup(tc);
  await host.validate("verifier", "jwks", config);
  const invalid = (path: string) => (e: unknown) =>
    e instanceof ProtocolError && e.diagnostics[0]?.path === path;
  for (const [c, path] of [
    [{ ...config, issuer: "http://login.example.com/" }, "/issuer"],
    [{ ...config, audience: "" }, "/audience"],
    [{ issuer: config.issuer, audience: "open-conduit" }, "/jwks_url"],
    [{ ...config, keys: { keys: [] } }, "/jwks_url"],
    [
      { ...config, jwks_url: "https://user:pw@login.example.com/keys" },
      "/jwks_url",
    ],
    [
      {
        issuer: config.issuer,
        audience: "a",
        keys: { keys: [{ kty: "RSA" }] },
      },
      "/keys",
    ],
  ] as const)
    await assert.rejects(
      host.validate("verifier", "jwks", c),
      invalid(path),
      JSON.stringify(c),
    );
  await assert.rejects(
    host.validate("verifier", "jwks", { issuer: config.issuer }),
    (e) => e instanceof ProtocolError && e.code === "invalid",
  );
});
