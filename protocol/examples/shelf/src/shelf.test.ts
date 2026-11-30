// The package's own tests, on the SDK's test host and test artifact
// provider: the destination passes the SDK's backup checks against
// temporary directories, and the store its artifact checks, each with its
// weakened mode failing. The Go suites hold the packaged binary to the
// same contract under a real host (integration TestTSShelf*).

import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import {
  artifactCases,
  backupCases,
  checkArtifactStore,
  checkBackupDestination,
  testArtifactProvider,
  testHost,
} from "@open-conduit/sdk/testing";
import { build, store } from "./fixtures.ts";

async function scratch(tc: { after: (fn: () => Promise<void>) => void }) {
  const dir = await mkdtemp(join(tmpdir(), "shelf-"));
  tc.after(() => rm(dir, { recursive: true, force: true }));
  let n = 0;
  return () => join(dir, `d${++n}`);
}

async function destination(
  tc: Parameters<typeof scratch>[0],
  mode: string[] = [],
) {
  const host = await testHost(build(mode)!);
  tc.after(async () => host.close());
  const fresh = await scratch(tc);
  return () => host.backupDestination("shelf", { config: { dir: fresh() } });
}

test("the destination passes the shared backup cases", async (tc) => {
  await checkBackupDestination(await destination(tc));
});

test("a corrupting destination fails them", async (tc) => {
  const c = backupCases.find((c) => c.name === "put_files_read_back_whole")!;
  await assert.rejects(c.check(await destination(tc, ["corrupting"])));
});

test("the destination's config must be an absolute directory", async (tc) => {
  const host = await testHost(build([])!);
  tc.after(async () => host.close());
  await host.validate("backup_destination", "shelf", { dir: "/mnt/nas" });
  for (const dir of ["relative", "/mnt/../etc"])
    await assert.rejects(host.validate("backup_destination", "shelf", { dir }));
});

test("the store passes the shared artifact cases", async (tc) => {
  const fresh = await scratch(tc);
  await checkArtifactStore({
    provider: testArtifactProvider(store([])!),
    location: fresh,
    nested: (location) => join(location, "inner"),
  });
});

test("a losing store fails them", async (tc) => {
  const fresh = await scratch(tc);
  const c = artifactCases.find(
    (c) => c.name === "commit_returns_size_media_type_and_digest",
  )!;
  await assert.rejects(
    c.check({
      provider: testArtifactProvider(store(["losing"])!),
      location: fresh,
    }),
  );
});

test("the store refuses a location that isn't an absolute path", async () => {
  await assert.rejects(
    testArtifactProvider(store([])!).open("relative/artifacts"),
  );
});
