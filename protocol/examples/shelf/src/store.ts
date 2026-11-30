// An artifact store, served over the artifact provider protocol, that
// keeps content in a directory: the location storage.json names is an
// absolute path.
//
//   <location>/data/<id>    an artifact's bytes
//   <location>/meta/<id>    its ref and when it was published, as JSON
//   <location>/owner.json   the installation that claimed the location
//   <location>/tmp/         content still being written or imported
//
// Content is written under tmp/ and renamed into data/, then its meta
// file is renamed into meta/: an artifact exists once its meta file does,
// so nothing is read or listed before it is committed. A read checks the
// bytes against the size and digest recorded at commit, so content
// damaged in place is refused as corrupt.
//
// A location belongs to one installation, recorded in owner.json. A claim
// is refused while another installation owns the location, a directory
// above it or one below it, so two daemons given the same storage.json
// never collect each other's content; only a forced takeover replaces the
// claim on the location itself.

import { createHash, randomBytes } from "node:crypto";
import { createReadStream } from "node:fs";
import {
  mkdir,
  open,
  readFile,
  readdir,
  rename,
  rm,
  writeFile,
} from "node:fs/promises";
import { dirname, isAbsolute, join, normalize } from "node:path";
import {
  type ArtifactBackend,
  ArtifactCode,
  ArtifactError,
  type ArtifactStore,
  type ArtifactWriter,
  type StoredArtifact,
  type StoredArtifactRef,
} from "@open-conduit/sdk";

/** How the store misbehaves, for the negative controls in fixtures.ts: losing answers a commit with a ref but keeps nothing. */
export interface StoreDefects {
  losing?: boolean;
}

const ownerFile = "owner.json";
const ownDirs = new Set(["data", "meta", "tmp"]);
const idPattern = /^[0-9a-f]{32}$/;

const invalid = () => new ArtifactError(ArtifactCode.Invalid);
const notFound = () => new ArtifactError(ArtifactCode.NotFound);

interface Meta {
  ref: StoredArtifactRef;
  published_at: string;
}

const isMissing = (err: unknown) =>
  (err as NodeJS.ErrnoException)?.code === "ENOENT";

/** Writes data to path through a file beside it, so a reader sees all of it or none. */
async function writeAtomically(
  tmpDir: string,
  path: string,
  data: string | Uint8Array,
): Promise<void> {
  const tmp = join(tmpDir, `${randomBytes(12).toString("hex")}.part`);
  await writeFile(tmp, data, { mode: 0o600 });
  await rename(tmp, path);
}

async function syncFile(path: string): Promise<void> {
  const f = await open(path, "r");
  try {
    await f.sync();
  } finally {
    await f.close();
  }
}

/** The installation that claimed dir, if one has. */
async function ownerOf(dir: string): Promise<string | undefined> {
  try {
    const o = JSON.parse(await readFile(join(dir, ownerFile), "utf8")) as {
      installation?: unknown;
    };
    return typeof o.installation === "string" ? o.installation : undefined;
  } catch (err) {
    if (isMissing(err)) return undefined;
    throw err;
  }
}

/** The claims in directories below dir, by directory. */
async function claimsBelow(dir: string): Promise<[string, string][]> {
  const out: [string, string][] = [];
  let entries;
  try {
    entries = await readdir(dir, { withFileTypes: true });
  } catch (err) {
    if (isMissing(err)) return out;
    throw err;
  }
  for (const e of entries) {
    // A store's own directories hold no store, and data/ holds every artifact.
    if (!e.isDirectory() || ownDirs.has(e.name)) continue;
    const sub = join(dir, e.name);
    const owner = await ownerOf(sub);
    if (owner !== undefined) out.push([sub, owner]);
    out.push(...(await claimsBelow(sub)));
  }
  return out;
}

/** An installation other than installation with a claim on a directory above dir or below it. */
async function nestedOwner(
  dir: string,
  installation: string,
): Promise<string | undefined> {
  for (let up = dirname(dir); up !== dirname(up); up = dirname(up)) {
    const owner = await ownerOf(up);
    if (owner !== undefined && owner !== installation) return owner;
  }
  for (const [, owner] of await claimsBelow(dir))
    if (owner !== installation) return owner;
  return undefined;
}

const ownedElsewhere = (owner: string) =>
  new ArtifactError(
    ArtifactCode.OwnedElsewhere,
    `installation ${owner} owns the artifact store's location`,
  );

class DirectoryStore implements ArtifactStore {
  readonly shared = false;
  readonly #dir: string;
  readonly #defects: StoreDefects;

  constructor(dir: string, defects: StoreDefects) {
    this.#dir = dir;
    this.#defects = defects;
  }

  get #data() {
    return join(this.#dir, "data");
  }
  get #meta() {
    return join(this.#dir, "meta");
  }
  get #tmp() {
    return join(this.#dir, "tmp");
  }

  async prepare(): Promise<void> {
    for (const d of [this.#data, this.#meta, this.#tmp])
      await mkdir(d, { recursive: true, mode: 0o700 });
  }

  async #read(id: string): Promise<Meta | undefined> {
    if (!idPattern.test(id)) return undefined;
    try {
      return JSON.parse(await readFile(join(this.#meta, id), "utf8")) as Meta;
    } catch (err) {
      if (isMissing(err)) return undefined;
      throw err;
    }
  }

  /** The stored artifact ref names: NotFound if there is none, Invalid if ref doesn't match it. */
  async #checked(ref: StoredArtifactRef): Promise<Meta> {
    const m = await this.#read(ref.id);
    if (m === undefined) throw notFound();
    if (
      m.ref.size !== ref.size ||
      m.ref.mediaType !== ref.mediaType ||
      (ref.sha256 !== undefined && ref.sha256 !== m.ref.sha256)
    )
      throw invalid();
    return m;
  }

  /** Publishes the content at tmp as ref: its bytes, then its meta file. */
  async #publish(tmp: string, ref: StoredArtifactRef): Promise<void> {
    if (this.#defects.losing) {
      await rm(tmp, { force: true });
      return;
    }
    await syncFile(tmp);
    await rename(tmp, join(this.#data, ref.id));
    const meta: Meta = { ref, published_at: new Date().toISOString() };
    await writeAtomically(
      this.#tmp,
      join(this.#meta, ref.id),
      JSON.stringify(meta),
    );
  }

  create(mediaType: string): ArtifactWriter {
    const tmp = join(this.#tmp, randomBytes(12).toString("hex"));
    const hash = createHash("sha256");
    let size = 0;
    let file: Promise<import("node:fs/promises").FileHandle> | undefined;
    let done = false;
    const handle = () => (file ??= open(tmp, "w", 0o600));
    return {
      write: async (chunk) => {
        if (done) throw invalid();
        await (await handle()).write(chunk);
        hash.update(chunk);
        size += chunk.length;
      },
      commit: async () => {
        if (done) throw invalid();
        done = true;
        await (await handle()).close();
        const ref: StoredArtifactRef = {
          id: randomBytes(16).toString("hex"),
          size,
          mediaType,
          sha256: hash.digest("hex"),
        };
        await this.#publish(tmp, ref);
        return ref;
      },
      close: async () => {
        if (done) throw invalid();
        done = true;
        if (file !== undefined) await (await file).close();
        await rm(tmp, { force: true });
      },
    };
  }

  async open(ref: StoredArtifactRef): Promise<AsyncIterable<Uint8Array>> {
    const m = await this.#checked(ref);
    const path = join(this.#data, m.ref.id);
    return (async function* () {
      const hash = createHash("sha256");
      let size = 0;
      for await (const chunk of createReadStream(path)) {
        const b = chunk as Buffer;
        hash.update(b);
        size += b.length;
        if (size > m.ref.size) throw new ArtifactError(ArtifactCode.Corrupt);
        yield new Uint8Array(b.buffer, b.byteOffset, b.byteLength);
      }
      if (size !== m.ref.size || hash.digest("hex") !== m.ref.sha256)
        throw new ArtifactError(ArtifactCode.Corrupt);
    })();
  }

  async delete(ref: StoredArtifactRef): Promise<void> {
    if ((await this.#read(ref.id)) === undefined) return;
    await this.#checked(ref);
    // The meta file goes first, so the artifact is gone before its bytes.
    await rm(join(this.#meta, ref.id), { force: true });
    await rm(join(this.#data, ref.id), { force: true });
  }

  async list(after: string, limit: number): Promise<StoredArtifact[]> {
    if (!Number.isInteger(limit) || limit < 1 || limit > 1000) throw invalid();
    const ids = (await readdir(this.#meta))
      .filter((id) => idPattern.test(id) && id > after)
      .sort();
    const out: StoredArtifact[] = [];
    for (const id of ids) {
      if (out.length === limit) break;
      const m = await this.#read(id);
      if (m !== undefined)
        out.push({ ref: m.ref, publishedAt: new Date(m.published_at) });
    }
    return out;
  }

  async import(
    ref: StoredArtifactRef,
    body: AsyncIterable<Uint8Array>,
  ): Promise<void> {
    if (!idPattern.test(ref.id) || ref.size < 0) throw invalid();
    if ((await this.#read(ref.id)) !== undefined)
      throw new ArtifactError(ArtifactCode.Conflict);
    const tmp = join(this.#tmp, randomBytes(12).toString("hex"));
    const hash = createHash("sha256");
    let size = 0;
    const f = await open(tmp, "w", 0o600);
    try {
      for await (const chunk of body) {
        size += chunk.length;
        if (size > ref.size) throw new ArtifactError(ArtifactCode.Corrupt);
        hash.update(chunk);
        await f.write(chunk);
      }
    } catch (err) {
      await f.close();
      await rm(tmp, { force: true });
      throw err;
    }
    await f.close();
    const digest = hash.digest("hex");
    if (
      size !== ref.size ||
      (ref.sha256 !== undefined && ref.sha256 !== digest)
    ) {
      await rm(tmp, { force: true });
      throw new ArtifactError(ArtifactCode.Corrupt);
    }
    await this.#publish(tmp, { ...ref, sha256: digest });
  }

  async claim(o: { installation: string; takeOver?: boolean }): Promise<void> {
    if (o.installation === "") throw invalid();
    // A takeover replaces only the claim on this location.
    const nested = await nestedOwner(this.#dir, o.installation);
    if (nested !== undefined) throw ownedElsewhere(nested);
    const owner = await ownerOf(this.#dir);
    if (owner !== undefined && owner !== o.installation && !o.takeOver)
      throw ownedElsewhere(owner);
    if (owner !== o.installation)
      await writeAtomically(
        this.#tmp,
        join(this.#dir, ownerFile),
        JSON.stringify({ installation: o.installation }),
      );
  }

  async checkOwner(installation: string): Promise<void> {
    const owner = await ownerOf(this.#dir);
    if (owner !== undefined && owner !== installation)
      throw ownedElsewhere(owner);
  }
}

export function backend(defects: StoreDefects = {}): ArtifactBackend {
  return {
    open: async (location) => {
      if (!isAbsolute(location) || normalize(location) !== location)
        throw invalid();
      const s = new DirectoryStore(location, defects);
      await s.prepare();
      return s;
    },
  };
}

/** For tests: a stored artifact's bytes, to damage in place. */
export function dataPath(location: string, id: string): string {
  return join(location, "data", id);
}
