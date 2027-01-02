// Secret reference schemes: secret.serve, secret.store and secret.delete as
// protocol/sdk serves them, over the test host. The write cases mirror
// conformance.SecretWriterCases, which the example vault package passes
// against a real host (integration TestTSVaultSecretSuites); here they hold
// the SDK's side, with providers that ignore a write or replace another
// owner's as the negative controls.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  ProtocolError,
  SecretRefusal,
  SecretUnowned,
  validSecretCode,
} from "./errors.ts";
import { extension } from "./extension.ts";
import { t as types } from "./schema.ts";
import { testHost, type TestSecretProvider } from "./testing.ts";

const scheme = "acme-vault";

/** A vault held in memory; ignoring keeps nothing it is given, careless replaces and deletes whoever stored a value. */
function vault(o: { ignoring?: boolean; careless?: boolean } = {}) {
  const values = new Map<string, string>();
  const owners = new Map<string, string>();
  const mine = (ref: string, owner: string) => {
    const o2 = owners.get(ref);
    if (o2 !== undefined && o2 !== owner && !o.careless)
      throw new SecretRefusal(SecretUnowned);
  };
  return extension("acme", { version: "0.1.0" }).secretScheme(scheme, {
    summary: "a path in the acme vault",
    serve: ({ reference }) => {
      const v = values.get(reference);
      if (v === undefined) throw new SecretRefusal("not_found");
      return v;
    },
    store: ({ name, value, owner }) => {
      const ref = `kv/open-conduit/${name}`;
      mine(ref, owner);
      if (!o.ignoring) {
        values.set(ref, value);
        owners.set(ref, owner);
      }
      return ref;
    },
    delete: ({ reference, owner }) => {
      mine(reference, owner);
      values.delete(reference);
      owners.delete(reference);
    },
  });
}

async function provider(
  t: { after: (fn: () => void) => void },
  ext = vault(),
): Promise<TestSecretProvider> {
  const host = await testHost(ext);
  t.after(() => host.close());
  return host.secretProvider(scheme);
}

const refusedWith = (code: string) => (e: unknown) =>
  e instanceof SecretRefusal && e.code === code;

// conformance.SecretWriterCases, case for case.
const owner = "store-0001";
const other = "store-0002";
const writerCases: Record<string, (p: TestSecretProvider) => Promise<void>> = {
  async stored_is_served(p) {
    const ref = await p.store("app-token", "s3cr3t-one", { owner });
    assert.ok(!ref.includes("s3cr3t-one"), "the reference carries the value");
    assert.equal(await p.serve(ref), "s3cr3t-one");
  },
  async replaced_is_served(p) {
    await p.store("app-token", "s3cr3t-one", { owner });
    const ref = await p.store("app-token", "s3cr3t-two", { owner });
    assert.equal(await p.serve(ref), "s3cr3t-two");
  },
  async names_kept_apart(p) {
    const a = await p.store("first", "value-a", { owner });
    const b = await p.store("second", "value-b", { owner });
    assert.notEqual(a, b);
    assert.equal(await p.serve(a), "value-a");
    assert.equal(await p.serve(b), "value-b");
  },
  async deleted_is_refused(p) {
    const ref = await p.store("app-token", "s3cr3t-one", { owner });
    await p.delete(ref, { owner });
    await assert.rejects(
      p.serve(ref),
      (e: unknown) => e instanceof SecretRefusal && validSecretCode(e.code),
    );
    await p.delete(ref, { owner });
  },
  async other_owner_refused(p) {
    const ref = await p.store("app-token", "s3cr3t-one", { owner });
    await assert.rejects(
      p.store("app-token", "s3cr3t-two", { owner: other }),
      refusedWith(SecretUnowned),
    );
    await assert.rejects(
      p.delete(ref, { owner: other }),
      refusedWith(SecretUnowned),
    );
    assert.equal(await p.serve(ref), "s3cr3t-one");
  },
};

test("a secret scheme is declared in the manifest, writable with store and delete", () => {
  assert.deepEqual(vault().manifest.provides.secret_schemes, [
    { scheme, summary: "a path in the acme vault", writable: true },
  ]);
  const readOnly = extension("acme", { version: "0.1.0" }).secretScheme(
    scheme,
    { serve: () => "v" },
  );
  assert.deepEqual(readOnly.manifest.provides.secret_schemes, [{ scheme }]);
  assert.throws(() =>
    extension("acme", { version: "0.1.0" }).secretScheme(scheme, {
      serve: () => "v",
      store: () => "ref",
    }),
  );
  assert.throws(() => readOnly.secretScheme(scheme, { serve: () => "v" }));
});

test("a scheme's store config is checked before a value is stored", async (t) => {
  const ext = extension("acme", { version: "0.1.0" }).secretScheme(scheme, {
    serve: () => "v",
    store: () => "ref",
    delete: () => {},
    storeConfig: types.object({ prefix: types.optional(types.string()) }),
  });
  assert.deepEqual(ext.manifest.provides.secret_schemes, [
    { scheme, writable: true, store_config: true },
  ]);
  const host = await testHost(ext);
  t.after(() => host.close());
  const check = (config: unknown) =>
    host.call("validate", { kind: "secret_store", type: scheme, config });
  await check({ prefix: "prod/" });
  await assert.rejects(check({ prefix: 1 }));
});

for (const [name, check] of Object.entries(writerCases))
  test(`a writable scheme passes the writer case ${name}`, async (t) => {
    await check(await provider(t));
  });

// The negative controls: each fails at least one writer case.
for (const [name, o] of Object.entries({
  ignoring: { ignoring: true },
  careless: { careless: true },
}))
  test(`the ${name} provider fails the writer cases`, async (t) => {
    let failed = 0;
    for (const check of Object.values(writerCases))
      await check(await provider(t, vault(o))).catch(() => failed++);
    assert.ok(failed > 0, `the ${name} provider passed every writer case`);
  });

test("a refusal crosses as its code, and an empty value as empty", async (t) => {
  let answer: () => string = () => "";
  const host = await testHost(
    extension("acme", { version: "0.1.0" }).secretScheme(scheme, {
      serve: () => answer(),
    }),
  );
  t.after(() => host.close());
  assert.deepEqual(await host.serveSecret(scheme, "kv/app"), {
    code: "empty",
  });
  answer = () => {
    throw new SecretRefusal("denied");
  };
  assert.deepEqual(await host.serveSecret(scheme, "kv/app"), {
    code: "denied",
  });
  answer = () => "s3cr3t";
  assert.deepEqual(await host.serveSecret(scheme, "kv/app"), {
    value: "s3cr3t",
  });
});

test("a provider's failure crosses without its text, and nothing is logged", async (t) => {
  const leak = "token=hunter2";
  const host = await testHost(
    extension("acme", { version: "0.1.0" }).secretScheme(scheme, {
      serve: () => {
        throw new Error(`vault said ${leak}`);
      },
      store: ({ value }) => {
        throw new ProtocolError("invalid", `refused ${value}`);
      },
      delete: () => {
        throw new TypeError(leak);
      },
    }),
  );
  t.after(() => host.close());
  const logged: string[] = [];
  const write = process.stderr.write.bind(process.stderr);
  process.stderr.write = ((chunk: string | Uint8Array) => {
    logged.push(String(chunk));
    return true;
  }) as typeof process.stderr.write;
  t.after(() => {
    process.stderr.write = write;
  });
  const internal = (e: unknown) =>
    e instanceof ProtocolError &&
    e.code === "internal" &&
    !e.message.includes("hunter2") &&
    !e.message.includes("s3cr3t");
  await assert.rejects(host.serveSecret(scheme, "kv/app"), internal);
  await assert.rejects(
    host.storeSecret(scheme, "app-token", "s3cr3t"),
    internal,
  );
  await assert.rejects(host.deleteSecret(scheme, "kv/app"), internal);
  process.stderr.write = write;
  // Not even that the request failed (extension-packaging.md).
  assert.deepEqual(
    logged.filter((l) => l.includes("secret.")),
    [],
  );
  assert.ok(!/hunter2|s3cr3t/.test(logged.join("")));
});

test("a store that answers no reference is refused as no_reference", async (t) => {
  const host = await testHost(
    extension("acme", { version: "0.1.0" }).secretScheme(scheme, {
      serve: () => "v",
      store: () => "",
      delete: () => {},
    }),
  );
  t.after(() => host.close());
  assert.deepEqual(await host.storeSecret(scheme, "app-token", "v"), {
    code: "no_reference",
  });
});

test("a read-only scheme, or one not declared, is not found", async (t) => {
  const host = await testHost(
    extension("acme", { version: "0.1.0" }).secretScheme(scheme, {
      serve: () => "v",
    }),
  );
  t.after(() => host.close());
  const notFound = (e: unknown) =>
    e instanceof ProtocolError && e.code === "method_not_found";
  await assert.rejects(host.storeSecret(scheme, "x", "y"), notFound);
  await assert.rejects(host.deleteSecret(scheme, "x"), notFound);
  await assert.rejects(host.serveSecret("acme-other", "x"), notFound);
});
