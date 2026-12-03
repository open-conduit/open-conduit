// Backup destinations and artifact stores as the host reaches them, and
// the checks conformance.RunBackup and conformance.RunArtifacts hold a Go
// destination or store to, for a TypeScript one. A destination is reached
// through the test host (TestHost.backupDestination); an artifact provider
// through testArtifactProvider, which speaks the artifact provider
// protocol to it over in-memory streams as the host's
// artifactstore.Command does. Each check resolves when the package keeps
// the contract and rejects with what it broke. The Go suites, run against
// the packaged program under a real host, are the contract; these let a
// package's own tests hold it there first.

import { createHash } from "node:crypto";
import { PassThrough } from "node:stream";
import {
  type ArtifactBackend,
  ArtifactCode,
  ArtifactError,
  type StoredArtifactRef,
  ArtifactStoreChunk,
  ArtifactStoreVersion,
  type Ownership,
  type StoredArtifact,
  serveArtifactProvider,
} from "./artifactstore.ts";
import { BackupManifest, type BackupFile } from "./backup.ts";
import { OperationError, ProtocolError } from "./errors.ts";
import { Conn } from "./jsonrpc.ts";
import { type Infer, type Type, matches, t } from "./schema.ts";
import type { TestBackupDestination } from "./testing.ts";
import {
  ArtifactStoreHandle,
  ArtifactStoreInitializeResult,
  ArtifactStoreListResult,
  ArtifactStoreReadResult,
  ArtifactStoreRef,
} from "./wire.ts";

const fail = (message: string): never => {
  throw new Error(message);
};

const show = (v: unknown) => JSON.stringify(v);

const text = (b: Uint8Array) => Buffer.from(b).toString();
const bytesOf = (s: string) => new Uint8Array(Buffer.from(s));

// Backup destinations.

/** A fresh, empty target of the destination each call: two calls name targets that share nothing (conformance.BackupHarness). */
export type BackupTargets = () =>
  TestBackupDestination | Promise<TestBackupDestination>;

/** One guarantee of a backup destination (conformance.BackupCase). */
export interface BackupCase {
  name: string;
  check: (target: BackupTargets) => Promise<void>;
}

/** What a chunked read of the whole file returns. */
const backupChunk = 256 << 10;

async function readWhole(
  d: TestBackupDestination,
  bundle: string,
  path: string,
): Promise<Uint8Array> {
  const parts: Uint8Array[] = [];
  let at = 0;
  for (;;) {
    const { chunk, eof } = await d.read(bundle, path, at, backupChunk);
    if (chunk.length > backupChunk)
      fail(
        `read ${bundle}/${path} at ${at} answered ${chunk.length} bytes; asked for at most ${backupChunk}`,
      );
    parts.push(chunk);
    at += chunk.length;
    if (eof) return Buffer.concat(parts);
    if (chunk.length === 0)
      fail(`read ${bundle}/${path} at ${at} answered nothing before the end`);
  }
}

async function put(
  d: TestBackupDestination,
  bundle: string,
  path: string,
  body: Uint8Array,
): Promise<void> {
  await d.put(bundle, { path, size: body.length }, body);
}

async function paths(
  d: TestBackupDestination,
  bundle: string,
): Promise<Map<string, number>> {
  return new Map((await d.files(bundle)).map((f) => [f.path, f.size]));
}

/** size bytes that differ from offset to offset, so a read from the wrong place doesn't match. */
function body(size: number, seed: number): Uint8Array {
  const b = new Uint8Array(size);
  for (let i = 0; i < size; i++)
    b[i] = ((i * 7 + Math.floor(i / 251)) & 0xff) ^ seed;
  return b;
}

async function rejects(p: Promise<unknown>): Promise<boolean> {
  try {
    await p;
    return false;
  } catch {
    return true;
  }
}

/** The shared backup destination cases (conformance.BackupCases). */
export const backupCases: BackupCase[] = [
  {
    name: "put_files_read_back_whole",
    check: async (target) => {
      const d = await target();
      const files = new Map<string, Uint8Array>([
        ["conduit.db", body(2 * backupChunk + 1234, 1)],
        ["artifacts/ab/cd", bytesOf("artifact")],
        ["artifacts/empty", new Uint8Array()],
        [BackupManifest, bytesOf('{"files":3}')],
      ]);
      for (const [p, b] of files) await put(d, "conduit-1", p, b);
      const stored = await paths(d, "conduit-1");
      if (stored.size !== files.size)
        fail(`files lists ${show([...stored])}; want the ${files.size} put`);
      for (const [p, b] of files) {
        if (stored.get(p) !== b.length)
          fail(`files lists ${p} as ${stored.get(p)} bytes; want ${b.length}`);
        const got = await readWhole(d, "conduit-1", p);
        if (!Buffer.from(got).equals(Buffer.from(b)))
          fail(
            `${p} read back as ${got.length} bytes that differ from the ${b.length} put`,
          );
      }
    },
  },
  {
    name: "read_answers_from_the_offset_and_says_where_the_file_ends",
    check: async (target) => {
      const d = await target();
      const b = body(1000, 2);
      await put(d, "b", "conduit.db", b);
      for (const [offset, length, eofWanted] of [
        [100, 50, false],
        [0, 999, false],
        [950, 100, true],
        [990, 10, true],
      ] as const) {
        const { chunk, eof } = await d.read("b", "conduit.db", offset, length);
        const end = Math.min(offset + length, b.length);
        if (
          chunk.length === 0 ||
          chunk.length > length ||
          !Buffer.from(chunk).equals(
            Buffer.from(b.subarray(offset, offset + chunk.length)),
          )
        )
          fail(
            `read ${length} bytes from ${offset} answered ${chunk.length} bytes that aren't the file's from there`,
          );
        if (eof && offset + chunk.length < b.length)
          fail(
            `read ${length} bytes from ${offset} of a ${b.length}-byte file answered eof after ${chunk.length} bytes`,
          );
        if (offset + chunk.length === end && eof !== eofWanted)
          fail(
            `read ${length} bytes from ${offset} of a ${b.length}-byte file answered eof ${eof}; want ${eofWanted}`,
          );
      }
      if (!(await rejects(d.read("b", "missing.db", 0, 10))))
        fail("a file never put was read");
    },
  },
  {
    name: "only_bundles_holding_their_manifest_are_listed",
    check: async (target) => {
      const d = await target();
      await put(d, "partial", "conduit.db", bytesOf("abc"));
      for (const p of ["conduit.db", BackupManifest])
        await put(d, "complete", p, bytesOf("{}"));
      const names = await d.list();
      if (show(names) !== show(["complete"]))
        fail(
          `list = ${show(names)}; want only the bundle holding ${BackupManifest}, ["complete"]`,
        );
    },
  },
  {
    name: "an_unknown_bundle_has_no_files",
    check: async (target) => {
      const d = await target();
      const files = await d.files("never-put");
      if (files.length !== 0)
        fail(`a bundle never put has files ${show(files)}`);
    },
  },
  {
    // A stored file isn't meant to change, so a destination may be
    // write-once, but the host retries a put whose outcome it never
    // learned. The same file again succeeds; a different one replaces it
    // whole or fails and leaves the first.
    name: "putting_a_path_again_keeps_one_whole_file",
    check: async (target) => {
      const d = await target();
      const first = "the first, longer content";
      for (let i = 0; i < 2; i++)
        await put(d, "b", "conduit.db", bytesOf(first));
      const again = text(await readWhole(d, "b", "conduit.db"));
      if (again !== first)
        fail(
          `after putting the same file again it reads ${show(again)}; want ${show(first)}`,
        );
      const refused = await rejects(
        d.put("b", { path: "conduit.db", size: 6 }, bytesOf("second")),
      );
      const want = refused ? first : "second";
      const got = text(await readWhole(d, "b", "conduit.db"));
      const size = (await paths(d, "b")).get("conduit.db");
      if (got !== want || size !== want.length)
        fail(
          `after putting a different file (refused ${refused}) the path reads ${show(got)} and is listed as ${size} bytes; want ${show(want)}, ${want.length}`,
        );
    },
  },
  {
    name: "a_failed_or_short_put_leaves_nothing",
    check: async (target) => {
      const d = await target();
      await put(d, "b", "conduit.db", bytesOf("db"));
      const b = body(backupChunk + 100, 3);
      const failing = async function* () {
        yield b.subarray(0, backupChunk + 10);
        throw new Error("the reader failed");
      };
      if (
        !(await rejects(
          d.put("b", { path: BackupManifest, size: b.length }, failing()),
        ))
      )
        fail("a put whose reader failed succeeded");
      if (
        !(await rejects(
          d.put(
            "b",
            { path: "artifacts/short", size: b.length },
            b.subarray(0, b.length / 2),
          ),
        ))
      )
        fail("a put whose reader ended before the file's size succeeded");
      const stored = await paths(d, "b");
      if (stored.size !== 1 || stored.get("conduit.db") !== 2)
        fail(
          `after two failed puts the bundle holds ${show([...stored])}; want only conduit.db`,
        );
      const names = await d.list();
      if (names.length !== 0)
        fail(`a bundle whose manifest put failed is listed: ${show(names)}`);
    },
  },
  {
    name: "names_that_leave_the_bundle_are_refused",
    check: async (target) => {
      const d = await target();
      for (const [bundle, path] of [
        ["..", "conduit.db"],
        ["b/c", "conduit.db"],
        ["", "conduit.db"],
        ["b", "../other"],
        ["b", "/abs"],
        ["b", "a//b"],
        ["b", "a/./b"],
        ["b", ""],
      ] as const) {
        if (!(await rejects(d.put(bundle, { path, size: 1 }, bytesOf("x")))))
          fail(
            `a put to bundle ${show(bundle)}, path ${show(path)} was accepted`,
          );
      }
      const names = await d.list();
      if (names.length !== 0) fail(`refused puts left bundles ${show(names)}`);
    },
  },
  {
    name: "targets_share_nothing",
    check: async (target) => {
      const a = await target();
      const b = await target();
      for (const p of ["conduit.db", BackupManifest])
        await put(a, "conduit-1", p, bytesOf("{}"));
      const names = await b.list();
      const files: BackupFile[] = await b.files("conduit-1");
      if (names.length !== 0 || files.length !== 0)
        fail(
          `another target lists ${show(names)} and files ${show(files)} of what was put to the first`,
        );
    },
  },
];

/** The shared cases a destination declared prunable passes as well (conformance.BackupPruneCases). */
export const backupPruneCases: BackupCase[] = [
  {
    name: "stored_names_every_bundle_and_part_once",
    check: async (target) => {
      const d = await target();
      const other = await target();
      for (const [b, p] of [
        ["conduit-1", "conduit.db"],
        ["conduit-1", "artifacts/ab/cd"],
        ["conduit-1", BackupManifest],
        ["conduit-2", "conduit.db"],
        ["artifact-object-ab", "content"],
      ] as const)
        await put(d, b, p, bytesOf("x"));
      await put(other, "elsewhere", "conduit.db", bytesOf("x"));
      const stored = await d.stored();
      for (const s of stored)
        if (Number.isNaN(s.modified.getTime()) || s.modified.getTime() <= 0)
          fail(`stored names ${s.name} with no time`);
      const names = stored.map((s) => s.name).sort();
      const want = ["artifact-object-ab", "conduit-1", "conduit-2"];
      if (show(names) !== show(want))
        fail(`stored names ${show(names)}; want ${show(want)}`);
    },
  },
  {
    name: "delete_removes_one_file_and_a_bundle_without_its_manifest_is_not_listed",
    check: async (target) => {
      const d = await target();
      for (const b of ["conduit-1", "conduit-2"])
        for (const p of ["conduit.db", BackupManifest])
          await put(d, b, p, bytesOf("x"));
      await d.delete("conduit-1", BackupManifest);
      const names = await d.list();
      if (show(names) !== show(["conduit-2"]))
        fail(
          `with conduit-1's manifest deleted, list = ${show(names)}; want ["conduit-2"]`,
        );
      let held = await paths(d, "conduit-1");
      if (held.size !== 1 || held.get("conduit.db") !== 1)
        fail(
          `with its manifest deleted, conduit-1 holds ${show([...held])}; want only conduit.db`,
        );
      await d.delete("conduit-1", "conduit.db");
      held = await paths(d, "conduit-1");
      if (held.size !== 0)
        fail(`with every file deleted, conduit-1 holds ${show([...held])}`);
      const all = (await d.stored()).map((s) => s.name);
      if (show(all) !== show(["conduit-2"]))
        fail(
          `with conduit-1 deleted, stored = ${show(all)}; want only conduit-2`,
        );
    },
  },
  {
    name: "deleting_what_is_not_there_is_no_error",
    check: async (target) => {
      const d = await target();
      await put(d, "conduit-1", "conduit.db", bytesOf("x"));
      await d.delete("conduit-1", "conduit.db");
      await d.delete("conduit-1", "conduit.db");
      await d.delete("never-put", BackupManifest);
    },
  },
  {
    name: "delete_refuses_names_that_leave_the_bundle",
    check: async (target) => {
      const d = await target();
      await put(d, "b", "conduit.db", bytesOf("x"));
      for (const [b, p] of [
        ["..", "conduit.db"],
        ["b/c", "conduit.db"],
        ["", "conduit.db"],
        ["b", "../b/conduit.db"],
        ["b", "/abs"],
        ["b", "a//b"],
        ["b", "a/./b"],
        ["b", ""],
      ] as const)
        if (!(await rejects(d.delete(b, p))))
          fail(`a delete of bundle ${show(b)}, path ${show(p)} was accepted`);
      if ((await paths(d, "b")).size !== 1)
        fail("refused deletes left bundle b without conduit.db");
    },
  },
];

/** Runs every backup destination case, and the prune cases for a destination declared prunable, rejecting with the first a destination breaks (conformance.RunBackup). */
export async function checkBackupDestination(
  target: BackupTargets,
): Promise<void> {
  const prunes = (await target()).prunes;
  for (const c of prunes
    ? [...backupCases, ...backupPruneCases]
    : backupCases) {
    try {
      await c.check(target);
    } catch (err) {
      throw new Error(`${c.name}: ${(err as Error).message}`);
    }
  }
}

// Artifact stores.

/** Content being written to a store over the wire. */
export interface TestArtifactWriter {
  write(chunk: Uint8Array | string): Promise<void>;
  /** Publishes the content, refusing a ref that doesn't match what was written (ArtifactError Corrupt), as the host does. */
  commit(): Promise<StoredArtifactRef>;
  /** Abandons the content. */
  close(): Promise<void>;
}

/** A store opened at one location over its own connection, as the host's artifactstore.Command opens one. */
export interface TestArtifactStore {
  /** What the provider said at initialize: whether another host can reach the store, or undefined for no claim. */
  readonly shared: boolean | undefined;
  create(mediaType: string): Promise<TestArtifactWriter>;
  /** Reads ref's content to its end, refusing content that doesn't match its size or digest (ArtifactError Corrupt), as the host does. */
  read(ref: StoredArtifactRef): Promise<Uint8Array>;
  delete(ref: StoredArtifactRef): Promise<void>;
  list(after: string, limit: number): Promise<StoredArtifact[]>;
  /** Imports body as ref, refusing a source that doesn't match ref (ArtifactError Corrupt) before the provider would publish it, as the host does. */
  import(ref: StoredArtifactRef, body: Uint8Array | string): Promise<void>;
  claim(o: Ownership): Promise<void>;
  checkOwner(installation: string): Promise<void>;
  /** Ends the connection; the provider closes the store. */
  close(): Promise<void>;
}

/** An artifact provider served in this process, reached as the host reaches one. */
export interface TestArtifactProvider {
  open(location: string): Promise<TestArtifactStore>;
}

const artifactCodes = new Set<string>(Object.values(ArtifactCode));

/** An error the provider answered with, as the ArtifactError its code names. */
function storageError(err: unknown): unknown {
  if (
    (err instanceof ProtocolError || err instanceof OperationError) &&
    artifactCodes.has(err.code)
  ) {
    const message =
      err instanceof ProtocolError ? err.detail : (err as Error).message;
    return new ArtifactError(err.code as ArtifactCode, message || undefined);
  }
  return err;
}

const sha256 = (b: Uint8Array) => createHash("sha256").update(b).digest("hex");

function fromWire(r: Infer<typeof ArtifactStoreRef>): StoredArtifactRef {
  return {
    id: r.id,
    size: r.size,
    mediaType: r.media_type,
    ...(r.sha256 ? { sha256: r.sha256 } : {}),
  };
}

function toWire(r: StoredArtifactRef): Record<string, unknown> {
  return {
    id: r.id,
    size: r.size,
    media_type: r.mediaType,
    ...(r.sha256 ? { sha256: r.sha256 } : {}),
  };
}

const b64 = (b: Uint8Array) => Buffer.from(b).toString("base64");

/**
 * Serves backend as an artifact provider in this process: each open starts
 * a connection of its own, as the host starts a provider process, and
 * initializes it at the location.
 */
export function testArtifactProvider(
  backend: ArtifactBackend,
): TestArtifactProvider {
  return {
    open: async (location) => {
      const toProvider = new PassThrough();
      const fromProvider = new PassThrough();
      const served = serveArtifactProvider(backend, toProvider, fromProvider);
      const conn = new Conn(fromProvider, toProvider, () =>
        Promise.reject(new Error("the host serves nothing")),
      );
      const call = async <S extends Type<unknown>>(
        schema: S,
        method: string,
        p: unknown,
      ): Promise<Infer<S>> => {
        let raw: unknown;
        try {
          raw = await conn.call(`artifactstore.${method}`, p);
        } catch (err) {
          throw storageError(err);
        }
        if (!matches(schema, raw))
          fail(`malformed artifactstore.${method} result: ${show(raw)}`);
        return raw as Infer<S>;
      };
      const done = t.object({}, { open: true });
      const close = async () => {
        toProvider.end();
        await served.done;
      };
      let init: Infer<typeof ArtifactStoreInitializeResult>;
      try {
        init = await call(ArtifactStoreInitializeResult, "initialize", {
          version: ArtifactStoreVersion,
          location,
        });
      } catch (err) {
        await close();
        throw err;
      }
      if (init.version !== ArtifactStoreVersion)
        fail(`the provider answered version ${init.version}`);
      return {
        shared: init.shared,
        create: async (mediaType) => {
          const { handle } = await call(ArtifactStoreHandle, "create", {
            media_type: mediaType,
          });
          const hash = createHash("sha256");
          let size = 0;
          return {
            write: async (chunk) => {
              const b = typeof chunk === "string" ? bytesOf(chunk) : chunk;
              for (let at = 0; at < b.length; at += ArtifactStoreChunk) {
                const part = b.subarray(at, at + ArtifactStoreChunk);
                await call(done, "write", { handle, chunk: b64(part) });
                hash.update(part);
                size += part.length;
              }
            },
            commit: async () => {
              const ref = fromWire(
                await call(ArtifactStoreRef, "commit", { handle }),
              );
              const digest = hash.copy().digest("hex");
              if (
                ref.id === "" ||
                ref.size !== size ||
                ref.mediaType !== mediaType ||
                ref.sha256 !== digest
              )
                throw new ArtifactError(
                  ArtifactCode.Corrupt,
                  `the provider committed ${show(ref)} for ${size} bytes of ${mediaType} with digest ${digest}`,
                );
              return ref;
            },
            close: async () => {
              await call(done, "abort", { handle });
            },
          };
        },
        read: async (ref) => {
          const { handle } = await call(
            ArtifactStoreHandle,
            "open",
            toWire(ref),
          );
          const parts: Uint8Array[] = [];
          let size = 0;
          try {
            for (;;) {
              const r = await call(ArtifactStoreReadResult, "read", {
                handle,
              });
              const chunk = r.chunk
                ? new Uint8Array(Buffer.from(r.chunk, "base64"))
                : new Uint8Array();
              if (chunk.length === 0 && !r.eof)
                fail("artifactstore.read answered neither bytes nor eof");
              if (chunk.length > ArtifactStoreChunk)
                fail(`artifactstore.read answered ${chunk.length} bytes`);
              parts.push(chunk);
              size += chunk.length;
              if (size > ref.size)
                throw new ArtifactError(ArtifactCode.Corrupt);
              if (r.eof) break;
            }
          } finally {
            await call(done, "close_reader", { handle }).catch(() => {});
          }
          const content = Buffer.concat(parts);
          if (
            size !== ref.size ||
            (ref.sha256 !== undefined && sha256(content) !== ref.sha256)
          )
            throw new ArtifactError(ArtifactCode.Corrupt);
          return new Uint8Array(content);
        },
        delete: async (ref) => {
          await call(done, "delete", toWire(ref));
        },
        list: async (after, limit) =>
          (
            (
              await call(ArtifactStoreListResult, "list", {
                ...(after ? { after } : {}),
                limit,
              })
            ).items ?? []
          ).map((it) => ({
            ref: fromWire(it.ref),
            publishedAt: new Date(it.published_at),
          })),
        import: async (ref, source) => {
          const b = typeof source === "string" ? bytesOf(source) : source;
          const { handle } = await call(
            ArtifactStoreHandle,
            "import_begin",
            toWire(ref),
          );
          // The host stops a source that doesn't match before the
          // provider could publish it.
          if (
            b.length !== ref.size ||
            (ref.sha256 !== undefined && sha256(b) !== ref.sha256)
          ) {
            await call(done, "import_abort", { handle }).catch(() => {});
            throw new ArtifactError(ArtifactCode.Corrupt);
          }
          try {
            for (let at = 0; at < b.length; at += ArtifactStoreChunk)
              await call(done, "import_write", {
                handle,
                chunk: b64(b.subarray(at, at + ArtifactStoreChunk)),
              });
          } catch (err) {
            await call(done, "import_abort", { handle }).catch(() => {});
            throw err;
          }
          await call(done, "import_finish", { handle });
        },
        claim: async (o) => {
          await call(done, "claim", {
            installation: o.installation,
            ...(o.takeOver ? { take_over: true } : {}),
          });
        },
        checkOwner: async (installation) => {
          await call(done, "check_owner", { installation });
        },
        close,
      };
    },
  };
}

/** A provider to check, and where its stores go (conformance.ArtifactHarness). */
export interface ArtifactFixture {
  provider: TestArtifactProvider;
  /** A fresh, empty location each call. */
  location: () => string | Promise<string>;
  /** A location inside location, for a backend whose locations nest (a prefix, a directory); leave it out when they don't. */
  nested?: (location: string) => string;
}

/** One guarantee of an artifact store (conformance.ArtifactCase). */
export interface ArtifactCase {
  name: string;
  check: (f: ArtifactFixture) => Promise<void>;
}

/** The installations the ownership cases claim as (conformance's). */
const firstInstallation = "0123456789abcdef0123456789abcdef";
const secondInstallation = "fedcba9876543210fedcba9876543210";

async function code(p: Promise<unknown>): Promise<string> {
  try {
    await p;
    return "none";
  } catch (err) {
    return err instanceof ArtifactError ? err.code : `${err}`;
  }
}

async function want(
  p: Promise<unknown>,
  expected: ArtifactCode,
  what: string,
): Promise<void> {
  const got = await code(p);
  if (got !== expected) fail(`${what}: got ${got}, want ${expected}`);
}

async function publish(
  s: TestArtifactStore,
  mediaType: string,
  content: string,
): Promise<StoredArtifactRef> {
  const w = await s.create(mediaType);
  await w.write(content);
  return w.commit();
}

async function listAll(
  s: TestArtifactStore,
  limit: number,
): Promise<StoredArtifact[]> {
  const out: StoredArtifact[] = [];
  let after = "";
  for (;;) {
    const page = await s.list(after, limit);
    if (page.length > limit)
      fail(`a list page of limit ${limit} held ${page.length}`);
    out.push(...page);
    if (page.length < limit) return out;
    after = page[page.length - 1]!.ref.id;
  }
}

async function listed(
  s: TestArtifactStore,
): Promise<Map<string, StoredArtifactRef>> {
  return new Map((await listAll(s, 100)).map((a) => [a.ref.id, a.ref]));
}

const same = (a: StoredArtifactRef | undefined, b: StoredArtifactRef) =>
  a !== undefined &&
  a.id === b.id &&
  a.size === b.size &&
  a.mediaType === b.mediaType &&
  (a.sha256 ?? "") === (b.sha256 ?? "");

/** Opens a fresh store, runs fn on it and closes it. */
async function withStore(
  f: ArtifactFixture,
  fn: (s: TestArtifactStore, location: string) => Promise<void>,
): Promise<void> {
  const location = await f.location();
  const s = await f.provider.open(location);
  try {
    await fn(s, location);
  } finally {
    await s.close();
  }
}

async function claimAs(
  f: ArtifactFixture,
  location: string,
  o: Ownership,
): Promise<void> {
  const s = await f.provider.open(location);
  try {
    await s.claim(o);
  } finally {
    await s.close();
  }
}

/** The shared artifact store cases this test client can run (of conformance.ArtifactCases). */
export const artifactCases: ArtifactCase[] = [
  {
    name: "commit_returns_size_media_type_and_digest",
    check: (f) =>
      withStore(f, async (s) => {
        const ref = await publish(s, "text/plain", "hello artifact");
        const content = "hello artifact";
        if (
          ref.size !== content.length ||
          ref.mediaType !== "text/plain" ||
          ref.sha256 !== sha256(bytesOf(content))
        )
          fail(`commit returned ${show(ref)}`);
        const got = text(await s.read(ref));
        if (got !== content) fail(`read back ${show(got)}`);
      }),
  },
  {
    name: "abort_publishes_nothing",
    check: (f) =>
      withStore(f, async (s) => {
        const w = await s.create("text/plain");
        await w.write("abandoned");
        await w.close();
        if (!(await rejects(w.commit()))) fail("an aborted writer committed");
        const ids = await listed(s);
        if (ids.size !== 0)
          fail(`an aborted writer's content was listed: ${show([...ids])}`);
      }),
  },
  {
    name: "uncommitted_content_is_never_read_or_listed",
    check: (f) =>
      withStore(f, async (s) => {
        const w = await s.create("text/plain");
        await w.write("half of it");
        const other = await publish(s, "text/plain", "complete");
        const ids = await listed(s);
        if (ids.size !== 1 || !same(ids.get(other.id), other))
          fail(
            `with one writer unfinished and one committed, listed ${show([...ids])}, want only ${other.id}`,
          );
        await w.write(", then the rest");
        const ref = await w.commit();
        const got = text(await s.read(ref));
        if (got !== "half of it, then the rest") fail(`read back ${show(got)}`);
      }),
  },
  {
    name: "commit_and_close_happen_once",
    check: (f) =>
      withStore(f, async (s) => {
        const w = await s.create("text/plain");
        await w.write("once");
        const ref = await w.commit();
        if (!(await rejects(w.commit()))) fail("a second commit succeeded");
        if (!(await rejects(w.write("more"))))
          fail("a write after commit succeeded");
        if (!(await rejects(w.close()))) fail("a close after commit succeeded");
        const got = text(await s.read(ref));
        if (got !== "once") fail(`after the extra calls, read ${show(got)}`);
      }),
  },
  {
    name: "open_refuses_a_ref_that_does_not_match",
    check: (f) =>
      withStore(f, async (s) => {
        const ref = await publish(s, "text/plain", "checked");
        for (const [what, wrong] of [
          ["size", { ...ref, size: ref.size + 1 }],
          ["media type", { ...ref, mediaType: "application/octet-stream" }],
          ["digest", { ...ref, sha256: sha256(bytesOf("something else")) }],
        ] as const)
          await want(
            s.read(wrong),
            ArtifactCode.Invalid,
            `open with another ${what}`,
          );
        const gone = await publish(s, "text/plain", "to delete");
        await s.delete(gone);
        await want(
          s.read(gone),
          ArtifactCode.NotFound,
          "open of deleted content",
        );
        const { sha256: _, ...legacy } = ref;
        const got = text(await s.read(legacy));
        if (got !== "checked")
          fail(`open of a ref without a digest read ${show(got)}`);
      }),
  },
  {
    name: "committed_content_survives_reopen",
    check: async (f) => {
      const location = await f.location();
      let s = await f.provider.open(location);
      const ref = await publish(s, "text/plain", "durable");
      const w = await s.create("text/plain");
      await w.write("never committed");
      await s.close();
      s = await f.provider.open(location);
      try {
        const got = text(await s.read(ref));
        if (got !== "durable") fail(`after reopen read ${show(got)}`);
        const ids = await listed(s);
        if (ids.size !== 1 || !same(ids.get(ref.id), ref))
          fail(`after reopen listed ${show([...ids])}, want only ${ref.id}`);
      } finally {
        await s.close();
      }
    },
  },
  {
    name: "delete_is_idempotent_and_checks_the_ref",
    check: (f) =>
      withStore(f, async (s) => {
        const ref = await publish(s, "text/plain", "deleted twice");
        await want(
          s.delete({ ...ref, sha256: sha256(bytesOf("not this")) }),
          ArtifactCode.Invalid,
          "delete with another digest",
        );
        const got = text(await s.read(ref));
        if (got !== "deleted twice")
          fail(`a refused delete removed content: read ${show(got)}`);
        await s.delete(ref);
        await s.delete(ref);
        await want(s.read(ref), ArtifactCode.NotFound, "open after delete");
        const ids = await listed(s);
        if (ids.size !== 0) fail(`deleted content listed: ${show([...ids])}`);
      }),
  },
  {
    name: "list_pages_committed_content_once_in_id_order",
    check: (f) =>
      withStore(f, async (s) => {
        const committed = new Map<string, StoredArtifactRef>();
        for (let i = 0; i < 7; i++) {
          const ref = await publish(s, "text/plain", "x".repeat(i));
          committed.set(ref.id, ref);
        }
        for (const limit of [0, 1001])
          await want(
            s.list("", limit),
            ArtifactCode.Invalid,
            `list with limit ${limit}`,
          );
        for (const limit of [1, 3, 1000]) {
          const all = await listAll(s, limit);
          if (all.length !== committed.size)
            fail(
              `with limit ${limit} listed ${all.length} artifacts, want ${committed.size}`,
            );
          all.forEach((a, i) => {
            if (
              i > 0 &&
              !(
                Buffer.compare(
                  Buffer.from(a.ref.id),
                  Buffer.from(all[i - 1]!.ref.id),
                ) > 0
              )
            )
              fail(
                `with limit ${limit} listed ${a.ref.id} after ${all[i - 1]!.ref.id}: not in ID order`,
              );
            if (!same(committed.get(a.ref.id), a.ref))
              fail(
                `listed ${show(a.ref)}, committed ${show(committed.get(a.ref.id))}`,
              );
            if (
              Number.isNaN(a.publishedAt.getTime()) ||
              a.publishedAt.getTime() <= 0
            )
              fail(`listed ${a.ref.id} without a publication time`);
          });
        }
      }),
  },
  {
    name: "import_publishes_exactly_the_ref_or_nothing",
    check: async (f) => {
      let ref!: StoredArtifactRef;
      let legacy!: StoredArtifactRef;
      await withStore(f, async (source) => {
        ref = await publish(source, "text/plain", "restored");
        const { sha256: _, ...old } = await publish(
          source,
          "text/plain",
          "from before digests",
        );
        legacy = old;
      });
      await withStore(f, async (target) => {
        for (const [what, content] of [
          ["a short source", "restore"],
          ["a long source", "restored!"],
          ["another digest", "restorex"],
        ] as const)
          await want(
            target.import(ref, content),
            ArtifactCode.Corrupt,
            `import of ${what}`,
          );
        let ids = await listed(target);
        if (ids.size !== 0)
          fail(`failed imports left content listed: ${show([...ids])}`);
        await want(
          target.read(ref),
          ArtifactCode.NotFound,
          "failed imports left content readable",
        );
        await target.import(ref, "restored");
        await want(
          target.import(ref, "restored"),
          ArtifactCode.Conflict,
          "import of an ID the store holds",
        );
        const got = text(await target.read(ref));
        if (got !== "restored") fail(`imported content read ${show(got)}`);
        await target.import(legacy, "from before digests");
        ids = await listed(target);
        const full = {
          ...legacy,
          sha256: sha256(bytesOf("from before digests")),
        };
        if (!same(ids.get(ref.id), ref) || !same(ids.get(legacy.id), full))
          fail(
            `after import listed ${show([...ids])}, want ${show(ref)} and ${show(full)}`,
          );
      });
    },
  },
  {
    name: "identical_content_gets_a_new_id",
    check: (f) =>
      withStore(f, async (s) => {
        const a = await publish(s, "text/plain", "same bytes");
        const b = await publish(s, "text/plain", "same bytes");
        if (a.id === b.id)
          fail(`two commits of the same bytes share the ID ${a.id}`);
        await s.delete(a);
        const got = text(await s.read(b));
        if (got !== "same bytes")
          fail(`after deleting its twin, read ${show(got)}`);
      }),
  },
  {
    name: "a_claimed_location_refuses_another_installation",
    check: async (f) => {
      const location = await f.location();
      let ref!: StoredArtifactRef;
      const s = await f.provider.open(location);
      try {
        ref = await publish(s, "text/plain", "the first installation's");
      } finally {
        await s.close();
      }
      await claimAs(f, location, { installation: firstInstallation });
      await claimAs(f, location, { installation: firstInstallation }).catch(
        (err) =>
          fail(
            `the same installation claimed again, as a standby would: ${err}`,
          ),
      );
      await want(
        claimAs(f, location, { installation: secondInstallation }),
        ArtifactCode.OwnedElsewhere,
        "another installation's claim on a claimed location",
      );
      const x = await f.provider.open(location);
      try {
        const got = text(await x.read(ref));
        if (got !== "the first installation's")
          fail(`the first installation's content reads ${show(got)}`);
        await want(
          x.checkOwner(secondInstallation),
          ArtifactCode.OwnedElsewhere,
          "checkOwner for another installation",
        );
        await want(
          x.checkOwner(""),
          ArtifactCode.OwnedElsewhere,
          "checkOwner for no installation on a claimed location",
        );
        await x.checkOwner(firstInstallation);
        await want(
          x.claim({ installation: "" }),
          ArtifactCode.Invalid,
          "a claim naming no installation",
        );
      } finally {
        await x.close();
      }
    },
  },
  {
    name: "a_forced_take_over_replaces_the_claim",
    check: async (f) => {
      const location = await f.location();
      const x = await f.provider.open(location);
      try {
        await x.checkOwner("");
      } finally {
        await x.close();
      }
      await claimAs(f, location, { installation: firstInstallation });
      await claimAs(f, location, {
        installation: secondInstallation,
        takeOver: true,
      });
      await want(
        claimAs(f, location, { installation: firstInstallation }),
        ArtifactCode.OwnedElsewhere,
        "the former owner after a takeover",
      );
      await claimAs(f, location, { installation: secondInstallation });
    },
  },
  {
    name: "a_nested_location_is_refused_to_another_installation",
    check: async (f) => {
      if (f.nested === undefined) return;
      let outer = await f.location();
      await claimAs(f, outer, { installation: firstInstallation });
      for (const takeOver of [false, true])
        await want(
          claimAs(f, f.nested(outer), {
            installation: secondInstallation,
            takeOver,
          }),
          ArtifactCode.OwnedElsewhere,
          `a location inside another installation's (take over ${takeOver})`,
        );
      outer = await f.location();
      await claimAs(f, f.nested(outer), { installation: secondInstallation });
      await want(
        claimAs(f, outer, { installation: firstInstallation }),
        ArtifactCode.OwnedElsewhere,
        "a location holding another installation's",
      );
    },
  },
];

/** Runs every artifact case, rejecting with the first a store breaks (conformance.RunArtifacts). */
export async function checkArtifactStore(f: ArtifactFixture): Promise<void> {
  for (const c of artifactCases) {
    try {
      await c.check(f);
    } catch (err) {
      throw new Error(`${c.name}: ${(err as Error).message}`);
    }
  }
}
