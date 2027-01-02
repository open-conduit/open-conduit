// Backup destinations: backup_destination.* and validate (kind
// backup_destination) as protocol/sdk serves sdk.Extension.BackupDestinations,
// over the test host. The cases mirror conformance.BackupCases, which the
// example package passes against a real host (integration
// TestTSShelfBackup); here they hold the SDK's side, with destinations that
// corrupt a read, keep a failed put, list a partial bundle, trust any name
// or share their targets as the negative controls.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  type BackupFile,
  validBackupBundle,
  validBackupPath,
} from "./backup.ts";
import { ConfigError, ProtocolError } from "./errors.ts";
import { extension } from "./extension.ts";
import { MaxChunkBytes } from "./jsonrpc.ts";
import { t } from "./schema.ts";
import {
  backupCases,
  backupPruneCases,
  checkBackupDestination,
  testHost,
  type TestHost,
} from "./testing.ts";

const type = "acme-vault";

interface Defects {
  corrupting?: boolean;
  eager?: boolean;
  listingPartial?: boolean;
  trusting?: boolean;
  shared?: boolean;
  storingComplete?: boolean;
  deletingBundle?: boolean;
  strictDelete?: boolean;
  deletingUnsafe?: boolean;
}

/** A reference destination in memory, by target name and the config's bucket. */
function reference(d: Defects = {}) {
  const files = new Map<string, Uint8Array>();
  const modified = new Map<string, Date>();
  const where = (name: string, bucket: string) =>
    d.shared ? "" : `${bucket}/${name}`;
  const key = (w: string, bundle: string, path: string) =>
    `${w}\0${bundle}\0${path}`;
  const ext = extension("acme", { version: "0.1.0" }).backupDestination(type, {
    config: t.object({ bucket: t.string() }),
    fields: [{ name: "bucket", help: "the bucket", required: true }],
    validate: ({ bucket }) => {
      if (bucket.includes("/"))
        throw new ConfigError("/bucket", "invalid", "a bucket is one name");
      if (bucket === "old")
        throw new ConfigError([
          {
            path: "/bucket",
            code: "old",
            message: "was fine once",
            later: true,
          },
        ]);
    },
    put: async ({ name, config }, bundle, file, body) => {
      if (
        !d.trusting &&
        (!validBackupBundle(bundle) || !validBackupPath(file.path))
      )
        throw new ProtocolError("invalid", "unsafe name");
      const k = key(where(name, config.bucket), bundle, file.path);
      const parts: Uint8Array[] = [];
      try {
        for await (const chunk of body) parts.push(chunk);
      } catch (err) {
        if (d.eager) files.set(k, Buffer.concat(parts));
        throw err;
      }
      const all = Buffer.concat(parts);
      if (all.length !== file.size) throw new Error("short");
      files.set(k, new Uint8Array(all));
      modified.set(k, new Date());
    },
    list: ({ name, config }) => {
      const prefix = `${where(name, config.bucket)}\0`;
      const out = new Set<string>();
      for (const k of files.keys()) {
        if (!k.startsWith(prefix)) continue;
        const [bundle, path] = k.slice(prefix.length).split("\0");
        if (d.listingPartial || path === "manifest.json") out.add(bundle!);
      }
      return [...out].sort();
    },
    files: ({ name, config }, bundle) => {
      const prefix = key(where(name, config.bucket), bundle, "");
      const out: BackupFile[] = [];
      for (const [k, v] of files)
        if (k.startsWith(prefix))
          out.push({ path: k.slice(prefix.length), size: v.length });
      return out;
    },
    read: ({ name, config }, bundle, path, offset, length) => {
      const b = files.get(key(where(name, config.bucket), bundle, path));
      if (b === undefined) throw new ProtocolError("not_found", "no such file");
      const chunk = new Uint8Array(b.subarray(offset, offset + length));
      if (d.corrupting && chunk.length > 0) chunk[0]! ^= 0xff;
      return { chunk, eof: offset + chunk.length >= b.length };
    },
    stored: ({ name, config }) => {
      const prefix = `${where(name, config.bucket)}\0`;
      const newest = new Map<string, Date>();
      for (const k of files.keys()) {
        if (!k.startsWith(prefix)) continue;
        const [bundle, path] = k.slice(prefix.length).split("\0");
        if (d.storingComplete && path !== "manifest.json") continue;
        const at = modified.get(k)!;
        if (!(newest.get(bundle!)! >= at)) newest.set(bundle!, at);
      }
      return [...newest].map(([name, modified]) => ({ name, modified }));
    },
    delete: ({ name, config }, bundle, path) => {
      if (
        !d.deletingUnsafe &&
        (!validBackupBundle(bundle) || !validBackupPath(path))
      )
        throw new ProtocolError("invalid", "unsafe name");
      const k = key(where(name, config.bucket), bundle, path);
      if (!files.has(k) && d.strictDelete)
        throw new ProtocolError("not_found", "no such file");
      for (const f of [...files.keys()])
        if (
          f === k ||
          (d.deletingBundle &&
            f.startsWith(key(where(name, config.bucket), bundle, "")))
        )
          files.delete(f);
    },
  });
  return { ext, files };
}

async function served(
  tc: { after: (fn: () => void) => void },
  d: Defects = {},
): Promise<{ host: TestHost; files: Map<string, Uint8Array> }> {
  const { ext, files } = reference(d);
  const host = await testHost(ext);
  tc.after(() => host.close());
  return { host, files };
}

const targets = (host: TestHost) => {
  let n = 0;
  return () =>
    host.backupDestination(type, {
      name: "offsite",
      config: { bucket: `bucket-${++n}` },
    });
};

test("the manifest declares the destination type and its fields", () => {
  const { ext } = reference();
  assert.deepEqual(ext.manifest.provides.backup_destinations, [
    {
      type,
      fields: [{ name: "bucket", help: "the bucket", required: true }],
      prune: true,
    },
  ]);
  assert.throws(
    () => ext.backupDestination(type, reference().ext as never),
    /registered twice/,
  );
});

test("a destination prunes with both stored and delete, or neither", () => {
  const spec = reference().ext.manifest;
  assert.equal(spec.provides.backup_destinations?.[0]?.prune, true);
  assert.throws(
    () =>
      extension("acme", { version: "0.1.0" }).backupDestination(type, {
        put: () => {},
        list: () => [],
        files: () => [],
        read: () => ({ chunk: new Uint8Array(), eof: true }),
        stored: () => [],
      }),
    /needs both stored and delete/,
  );
});

test("a destination not declared prunable has no stored or delete", async (tc) => {
  const host = await testHost(
    extension("acme", { version: "0.1.0" }).backupDestination(type, {
      put: () => {},
      list: () => [],
      files: () => [],
      read: () => ({ chunk: new Uint8Array(), eof: true }),
    }),
  );
  tc.after(() => host.close());
  const d = host.backupDestination(type);
  assert.equal(d.prunes, false);
  await assert.rejects(
    d.stored(),
    (e) => e instanceof ProtocolError && e.code === "method_not_found",
  );
});

test("validate (kind backup_destination) checks the config's schema and the package's own rule", async (tc) => {
  const { host } = await served(tc);
  await host.validate("backup_destination", type, { bucket: "b" });
  await assert.rejects(
    host.validate("backup_destination", type, { bucket: 3 }),
    (e) => e instanceof ProtocolError && e.code === "invalid",
  );
  await assert.rejects(
    host.validate("backup_destination", type, { bucket: "a/b" }),
    (e) =>
      e instanceof ProtocolError &&
      e.diagnostics.some((d) => d.path === "/bucket"),
  );
  // A rule added later is an answer the host may pass over, not an error.
  await assert.rejects(
    host.validate("backup_destination", type, { bucket: "old" }),
    (e) => e instanceof ConfigError && e.diagnostics[0]?.later === true,
  );
});

test("the reference destination passes the shared backup cases", async (tc) => {
  const { host } = await served(tc);
  await checkBackupDestination(targets(host));
});

for (const [defect, fails] of [
  ["corrupting", "put_files_read_back_whole"],
  ["eager", "a_failed_or_short_put_leaves_nothing"],
  ["listingPartial", "only_bundles_holding_their_manifest_are_listed"],
  ["trusting", "names_that_leave_the_bundle_are_refused"],
  ["shared", "targets_share_nothing"],
  ["storingComplete", "stored_names_every_bundle_and_part_once"],
  [
    "deletingBundle",
    "delete_removes_one_file_and_a_bundle_without_its_manifest_is_not_listed",
  ],
  ["strictDelete", "deleting_what_is_not_there_is_no_error"],
  ["deletingUnsafe", "delete_refuses_names_that_leave_the_bundle"],
] as const) {
  test(`the ${defect} destination fails ${fails}`, async (tc) => {
    const { host } = await served(tc, { [defect]: true });
    const c = [...backupCases, ...backupPruneCases].find(
      (c) => c.name === fails,
    )!;
    await assert.rejects(c.check(targets(host)));
  });
}

test("a file crosses in chunks, and the put sees exactly its bytes", async (tc) => {
  const { host, files } = await served(tc);
  const d = host.backupDestination(type, { config: { bucket: "b" } });
  const body = new Uint8Array(2 * MaxChunkBytes + 7).map((_, i) => i % 251);
  await d.put("b1", { path: "conduit.db", size: body.length }, body);
  const stored = [...files.values()][0]!;
  assert.deepEqual(Buffer.from(stored), Buffer.from(body));
});

test("the SDK refuses chunks out of order, past the size, or for an unknown type", async (tc) => {
  const { host, files } = await served(tc);
  const target = {
    type,
    name: "offsite",
    config: {
      schema: "core.config.backup_destination.v1",
      data: { bucket: "b" },
    },
  };
  const write = (o: Record<string, unknown>) =>
    host.call("backup_destination.write", {
      target,
      bundle: "b1",
      path: "conduit.db",
      size: 4,
      upload: "u1",
      offset: 0,
      ...o,
    });
  const code = (c: string) => (e: unknown) =>
    e instanceof ProtocolError && e.code === c;
  // An upload starts only at offset 0.
  await assert.rejects(write({ offset: 2, chunk: "YWI=" }), code("conflict"));
  await write({ chunk: "YWI=" });
  // A chunk that skips ahead ends the upload: the put sees its body fail.
  await assert.rejects(write({ offset: 3, chunk: "Yw==" }), code("conflict"));
  await assert.rejects(write({ offset: 2, chunk: "Yw==" }), code("conflict"));
  // A final chunk short of the size never completes the file.
  await write({ upload: "u2", chunk: "YWI=" });
  await assert.rejects(
    write({ upload: "u2", offset: 2, chunk: "Yw==", final: true }),
    code("conflict"),
  );
  // Past the size.
  await assert.rejects(
    write({ upload: "u3", chunk: "YWJjZGU=" }),
    code("conflict"),
  );
  assert.equal(files.size, 0);
  await assert.rejects(
    host.call("backup_destination.list", {
      target: { ...target, type: "other" },
    }),
    code("not_found"),
  );
  await assert.rejects(
    host.call("backup_destination.read", {
      target,
      bundle: "b1",
      path: "conduit.db",
      offset: 0,
      length: MaxChunkBytes + 1,
    }),
    code("invalid"),
  );
});

test("an abort fails the put's body, so nothing of the file is stored", async (tc) => {
  const { host, files } = await served(tc);
  const target = {
    type,
    name: "offsite",
    config: {
      schema: "core.config.backup_destination.v1",
      data: { bucket: "b" },
    },
  };
  await host.call("backup_destination.write", {
    target,
    bundle: "b1",
    path: "conduit.db",
    size: 4,
    upload: "u1",
    offset: 0,
    chunk: "YWI=",
  });
  await host.call("backup_destination.abort", { upload: "u1" });
  // An abort of an upload already gone is no error.
  await host.call("backup_destination.abort", { upload: "u1" });
  assert.equal(files.size, 0);
});

test("a config that no longer matches the schema reaches no destination", async (tc) => {
  const { host } = await served(tc);
  const d = host.backupDestination(type, { config: { bucket: 7 } });
  await assert.rejects(
    d.list(),
    (e) => e instanceof ProtocolError && e.code === "invalid",
  );
});
