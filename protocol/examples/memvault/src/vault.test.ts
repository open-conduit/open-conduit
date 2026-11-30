// Unit tests: the vault served in-process on the SDK's test host. No
// daemon, network or clock, so they run in milliseconds; integration
// TestTSMemvaultSecretSuites runs the shared conformance cases against the
// packaged binary under a real host, and `make certify` certifies it.

import assert from "node:assert/strict";
import { test } from "node:test";
import { SecretRefusal, SecretUnowned } from "@open-conduit/sdk";
import { testHost } from "@open-conduit/sdk/testing";
import { build } from "./vault.ts";

async function vault(t: { after: (fn: () => void) => void }) {
  const host = await testHost(build());
  t.after(() => host.close());
  return host.secretProvider("memvault");
}

const refused = (code: string) => (e: unknown) =>
  e instanceof SecretRefusal && e.code === code;

test("memvault is declared as a writable secret scheme", () => {
  assert.deepEqual(build().manifest.provides.secret_schemes, [
    {
      scheme: "memvault",
      summary: "a value the daemon's secret store wrote to memvault",
      writable: true,
    },
  ]);
});

test("a stored value is served back through its reference until it is deleted", async (t) => {
  const p = await vault(t);
  const ref = await p.store("app-token", "s3cr3t", { owner: "store-1" });
  assert.equal(ref, "open-conduit/app-token");
  assert.equal(await p.serve(ref), "s3cr3t");
  await p.delete(ref, { owner: "store-1" });
  await assert.rejects(p.serve(ref), refused("not_found"));
  // Already gone is still deleted.
  await p.delete(ref, { owner: "store-1" });
});

test("another secret store can neither replace nor delete a value", async (t) => {
  const p = await vault(t);
  const ref = await p.store("app-token", "s3cr3t", { owner: "store-1" });
  await assert.rejects(
    p.store("app-token", "other", { owner: "store-2" }),
    refused(SecretUnowned),
  );
  await assert.rejects(
    p.delete(ref, { owner: "store-2" }),
    refused(SecretUnowned),
  );
  assert.equal(await p.serve(ref), "s3cr3t");
});
