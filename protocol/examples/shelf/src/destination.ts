// A backup destination, shelf, that keeps bundles in a directory the
// operator names: a mounted volume, a NAS share, a removable disk. A
// bundle is a directory of its files under it. A file is written beside
// the bundles first and renamed into place only once all of it is stored,
// so a put cut short leaves nothing, and a bundle is complete once it
// holds its manifest, which the host puts last. It prunes too: stored
// names every directory holding a file and delete removes one, so
// `backup prune` can keep the newest bundles.
//
//   settings.backup.destinations: [{ "name": "nas", "type": "shelf", "config": { "dir": "/mnt/nas/open-conduit" } }]

import { randomBytes } from "node:crypto";
import { createReadStream, createWriteStream } from "node:fs";
import { mkdir, open, readdir, rename, rm, stat } from "node:fs/promises";
import { dirname, isAbsolute, join, normalize } from "node:path";
import { pipeline } from "node:stream/promises";
import {
  BackupManifest,
  type BackupFile,
  Code,
  ConfigError,
  ProtocolError,
  type Extension,
  t,
  validBackupBundle,
  validBackupPath,
} from "@open-conduit/sdk";

/** How the destination misbehaves, for the negative controls in fixtures.ts: corrupting flips the first byte of every read. */
export interface DestinationDefects {
  corrupting?: boolean;
}

/** Where files are written before they are renamed into a bundle; no bundle name starts with ".". */
const incoming = ".incoming";

const config = t.object({
  dir: t.string({
    description: "The absolute directory bundles are kept in.",
  }),
});

function refuse(what: string): never {
  throw new ProtocolError(Code.Invalid, what);
}

function bundleDir(dir: string, bundle: string): string {
  if (!validBackupBundle(bundle)) refuse("not a bundle name");
  return join(dir, bundle);
}

function filePath(dir: string, bundle: string, path: string): string {
  if (!validBackupPath(path)) refuse("not a path inside a bundle");
  return join(bundleDir(dir, bundle), ...path.split("/"));
}

/** The files under root, as slash-separated paths below it, with when each was last written. */
async function walk(
  root: string,
  prefix = "",
): Promise<(BackupFile & { modified: Date })[]> {
  let entries;
  try {
    entries = await readdir(root, { withFileTypes: true });
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === "ENOENT") return [];
    throw err;
  }
  const out: (BackupFile & { modified: Date })[] = [];
  for (const e of entries) {
    const path = prefix === "" ? e.name : `${prefix}/${e.name}`;
    if (e.isDirectory()) out.push(...(await walk(join(root, e.name), path)));
    else if (e.isFile()) {
      const s = await stat(join(root, e.name));
      out.push({ path, size: s.size, modified: s.mtime });
    }
  }
  return out;
}

export function addDestination(
  ext: Extension,
  defects: DestinationDefects = {},
): Extension {
  return ext.backupDestination("shelf", {
    config,
    fields: [
      {
        name: "dir",
        help: "the absolute directory bundles are kept in",
        required: true,
      },
    ],
    validate: ({ dir }) => {
      if (!isAbsolute(dir) || normalize(dir) !== dir)
        throw new ConfigError(
          "/dir",
          "not_absolute",
          "dir must be an absolute, normalised path",
        );
    },
    put: async ({ config }, bundle, file, body) => {
      const target = filePath(config.dir, bundle, file.path);
      const tmpDir = join(config.dir, incoming);
      await mkdir(tmpDir, { recursive: true });
      const tmp = join(tmpDir, randomBytes(12).toString("hex"));
      try {
        // The SDK hands over exactly file.size bytes, or fails body.
        await pipeline(body, createWriteStream(tmp, { mode: 0o600 }));
        const f = await open(tmp, "r");
        try {
          await f.sync();
        } finally {
          await f.close();
        }
        await mkdir(dirname(target), { recursive: true });
        await rename(tmp, target);
      } catch (err) {
        await rm(tmp, { force: true });
        throw err;
      }
    },
    list: async ({ config }) => {
      let entries;
      try {
        entries = await readdir(config.dir, { withFileTypes: true });
      } catch (err) {
        if ((err as NodeJS.ErrnoException).code === "ENOENT") return [];
        throw err;
      }
      const out: string[] = [];
      for (const e of entries) {
        if (!e.isDirectory() || !validBackupBundle(e.name)) continue;
        const manifest = await stat(join(config.dir, e.name, BackupManifest))
          .then((s) => s.isFile())
          .catch(() => false);
        if (manifest) out.push(e.name);
      }
      return out.sort();
    },
    files: async ({ config }, bundle) =>
      (await walk(bundleDir(config.dir, bundle))).map(({ path, size }) => ({
        path,
        size,
      })),
    read: async ({ config }, bundle, path, offset, length) => {
      const p = filePath(config.dir, bundle, path);
      const size = await stat(p).then(
        (s) => s.size,
        (err: NodeJS.ErrnoException) => {
          if (err.code === "ENOENT")
            throw new ProtocolError(Code.NotFound, "no such file");
          throw err;
        },
      );
      const end = Math.min(offset + length, size);
      if (offset >= end) return { chunk: new Uint8Array(), eof: true };
      const parts: Buffer[] = [];
      for await (const part of createReadStream(p, {
        start: offset,
        end: end - 1,
      }))
        parts.push(part as Buffer);
      const chunk = new Uint8Array(Buffer.concat(parts));
      if (defects.corrupting && chunk.length > 0) chunk[0]! ^= 0xff;
      return { chunk, eof: end === size };
    },
    stored: async ({ config }) => {
      let entries;
      try {
        entries = await readdir(config.dir, { withFileTypes: true });
      } catch (err) {
        if ((err as NodeJS.ErrnoException).code === "ENOENT") return [];
        throw err;
      }
      const out = [];
      for (const e of entries) {
        if (!e.isDirectory() || !validBackupBundle(e.name)) continue;
        const files = await walk(join(config.dir, e.name));
        if (files.length === 0) continue;
        const newest = Math.max(...files.map((f) => f.modified.getTime()));
        out.push({ name: e.name, modified: new Date(newest) });
      }
      return out;
    },
    delete: async ({ config }, bundle, path) => {
      await rm(filePath(config.dir, bundle, path), { force: true });
    },
  });
}
