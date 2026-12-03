// Backup destinations: backup_destination.* as protocol/sdk serves
// sdk.Extension.BackupDestinations (protocol/sdk/backup.go). The host puts
// a file in chunks under an upload ID it chooses; the first chunk starts
// the destination's put, which reads the chunks as they arrive, and the
// answer to the final one says the file is stored. An error, or an abort,
// ends the upload, and the put sees its body fail.

import { Code, ConfigError, ProtocolError } from "./errors.ts";
import type { Context } from "./extension.ts";
import { Feed } from "./feed.ts";
import type { Host } from "./host.ts";
import { MaxChunkBytes } from "./jsonrpc.ts";
import { type Infer, type Type, matches } from "./schema.ts";
import type {
  BackupAbortParams,
  BackupDeleteParams,
  BackupFilesParams,
  BackupFilesResult,
  BackupListParams,
  BackupListResult,
  BackupReadParams,
  BackupReadResult,
  BackupStoredParams,
  BackupStoredResult,
  BackupTargetParams,
  BackupWriteParams,
  FieldDecl,
} from "./wire.ts";

/** The file whose presence makes a stored bundle complete (extension.BackupManifest). The host puts it last. */
export const BackupManifest = "manifest.json";

const bundleName = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;
const pathPart = /^[A-Za-z0-9._-]{1,255}$/;

/** Whether name can name a stored bundle (extension.ValidBackupBundle). */
export function validBackupBundle(name: string): boolean {
  return bundleName.test(name);
}

/**
 * Whether p is a safe relative path inside a bundle
 * (extension.ValidBackupPath): slash-separated plain names, none of them
 * "." or "..". Refuse a put to anything else, so nothing is stored outside
 * the bundle it names.
 */
export function validBackupPath(p: string): boolean {
  if (p === "" || p.length > 1024) return false;
  return p
    .split("/")
    .every((part) => part !== "." && part !== ".." && pathPart.test(part));
}

/** One configured destination (extension.BackupTarget). */
export interface BackupTarget<C = unknown> {
  /** The declared destination type. */
  type: string;
  /** The operator's name for the destination. */
  name: string;
  /** Its config, as the operator wrote it and validate accepted it. */
  config: C;
}

/** One file of a bundle: its slash-separated path inside the bundle and its size in bytes (extension.BackupFile). */
export interface BackupFile {
  path: string;
  size: number;
}

/** A name a target holds files under, and when the newest of them was stored (extension.BackupStored). */
export interface BackupStored {
  name: string;
  modified: Date;
}

/** Part of a stored file, and whether it reaches the file's end. */
export interface BackupChunk {
  chunk: Uint8Array;
  eof: boolean;
}

/**
 * A backup destination type (extension.BackupDestination), which
 * settings.backup.destinations[].type names: it stores backup bundles
 * somewhere other than the host's disk. The bytes are opaque to it, and
 * the host authenticates what it fetches against the operator's trust
 * keys, so a destination is never trusted for a bundle's integrity or
 * origin. Retention, versioning, object lock and encryption are the
 * destination owner's policy, not the package's.
 *
 * What is thrown crosses as its code when it is a ProtocolError or an
 * OperationError, and as internal otherwise.
 */
export interface BackupDestinationSpec<S extends Type<unknown>> {
  /** The destination config's schema: validate (kind backup_destination) refuses a config it doesn't match. */
  config?: S;
  /** The config's fields, for adapters and the config editor (manifest backup_destinations[].fields). */
  fields?: FieldDecl[];
  /**
   * Checks the schema can't express; throw to refuse the config. A
   * ConfigError says which field is wrong and why; anything else thrown is
   * reported only as invalid.
   */
  validate?: (config: Infer<S>) => void | Promise<void>;
  /**
   * Stores one file, reading body to its end: exactly file.size bytes,
   * after which the loop over body finishes. The file must become visible
   * only once all of it is stored, so if body throws (the host's reader
   * failed, or it aborted the upload) nothing of it may show. A stored
   * file isn't meant to change, so a destination may be write-once: the
   * host puts a path it holds only to retry a put whose outcome it never
   * learned. Putting a held path then succeeds for the same file and
   * throws for another, keeping what it holds; a destination that replaces
   * a path replaces it whole. Refuse a bundle or path that isn't
   * validBackupBundle or validBackupPath. ctx.signal aborts when the
   * upload is abandoned.
   */
  put: (
    t: BackupTarget<Infer<S>>,
    bundle: string,
    file: BackupFile,
    body: AsyncIterable<Uint8Array>,
    ctx: Context,
  ) => void | Promise<void>;
  /** The complete bundles: those holding BackupManifest. */
  list: (
    t: BackupTarget<Infer<S>>,
    ctx: Context,
  ) => string[] | Promise<string[]>;
  /**
   * A bundle's stored files. A bundle the destination doesn't hold has
   * none: that is an empty list, not an error, because the host asks
   * before uploading.
   */
  files: (
    t: BackupTarget<Infer<S>>,
    bundle: string,
    ctx: Context,
  ) => BackupFile[] | Promise<BackupFile[]>;
  /** Up to length bytes of a file from offset, and whether they reach its end. */
  read: (
    t: BackupTarget<Infer<S>>,
    bundle: string,
    path: string,
    offset: number,
    length: number,
    ctx: Context,
  ) => BackupChunk | Promise<BackupChunk>;
  /**
   * Everything the target holds a file under: complete bundles, bundles
   * cut short and the parts bundles share, each once, with when the newest
   * of its files was stored. With delete, it declares the type prunable
   * (extension.BackupPruner), so the host can prune a destination to the
   * bundles an operator keeps; give both or neither.
   */
  stored?: (
    t: BackupTarget<Infer<S>>,
    ctx: Context,
  ) => BackupStored[] | Promise<BackupStored[]>;
  /**
   * Removes one file. Deleting a file the target doesn't hold is not an
   * error, so a prune cut short can run again. Refuse a bundle or path that
   * isn't validBackupBundle or validBackupPath.
   */
  delete?: (
    t: BackupTarget<Infer<S>>,
    bundle: string,
    path: string,
    ctx: Context,
  ) => void | Promise<void>;
}

/** One put in progress, by the host's upload ID. */
interface Upload {
  feed: Feed;
  abort: AbortController;
  /** The put's outcome. */
  done: Promise<void>;
  next: number;
  size: number;
}

/** @internal How the server reaches a registered destination type. */
export interface BackupHandler {
  validate: (config: unknown) => Promise<void>;
  /** The target a request names, with its config checked against the schema. */
  target: (p: BackupTargetParams) => BackupTarget;
  spec: BackupDestinationSpec<Type<unknown>>;
}

/** @internal The handler for one destination type. */
export function backupHandler<S extends Type<unknown>>(
  spec: BackupDestinationSpec<S>,
  validateConfig: (
    schema: Type<unknown>,
    config: unknown,
    extra?: (config: never) => void | Promise<void>,
  ) => Promise<void>,
): BackupHandler {
  const schema = spec.config;
  return {
    validate: async (c) => {
      if (schema === undefined) {
        try {
          await spec.validate?.((c ?? {}) as Infer<S>);
        } catch (err) {
          if (err instanceof ConfigError) throw err;
          throw new ProtocolError(Code.Invalid, "invalid extension config");
        }
        return;
      }
      await validateConfig(schema, c, spec.validate as never);
    },
    target: (p) => {
      const config = p.config.data ?? {};
      // A stored config passed validate; one that no longer matches (a
      // package upgrade changed the schema) reaches no destination.
      if (schema !== undefined && !matches(schema, config))
        throw new ProtocolError(
          Code.Invalid,
          "the backup destination's config no longer matches its schema",
        );
      return { type: p.type, name: p.name, config };
    },
    spec: spec as unknown as BackupDestinationSpec<Type<unknown>>,
  };
}

function base64(b: Uint8Array): string {
  return Buffer.from(b.buffer, b.byteOffset, b.byteLength).toString("base64");
}

function fromBase64(s: string | undefined): Uint8Array {
  return s === undefined || s === ""
    ? new Uint8Array()
    : new Uint8Array(Buffer.from(s, "base64"));
}

/** @internal The uploads in progress on one connection, and backup_destination.* on them. */
export class BackupUploads {
  readonly #uploads = new Map<string, Upload>();
  readonly #find: (type: string) => BackupHandler | undefined;
  readonly #host: Host;

  constructor(find: (type: string) => BackupHandler | undefined, host: Host) {
    this.#find = find;
    this.#host = host;
  }

  #handler(type: string): BackupHandler {
    const h = this.#find(type);
    if (h === undefined)
      throw new ProtocolError(
        Code.NotFound,
        `no backup destination of type ${type}`,
      );
    return h;
  }

  /** Ends every put still in progress, as the connection closes. */
  close(): void {
    for (const [id, u] of this.#uploads) {
      this.#uploads.delete(id);
      u.feed.fail(new ProtocolError(Code.Cancelled, "the host went away"));
      u.abort.abort();
    }
  }

  async write(p: BackupWriteParams): Promise<object> {
    const chunk = fromBase64(p.chunk);
    if (chunk.length > MaxChunkBytes || p.upload === "" || p.size < 0)
      throw new ProtocolError(Code.Invalid, "an invalid backup chunk");
    let u = this.#uploads.get(p.upload);
    if (u === undefined) {
      if (p.offset !== 0)
        throw new ProtocolError(
          Code.Conflict,
          "no backup upload in progress under that ID",
        );
      const h = this.#handler(p.target.type);
      const target = h.target(p.target);
      const feed = new Feed();
      // The put outlives each write, so it runs until the final chunk or
      // an abort, not the first write's request.
      const abort = new AbortController();
      const done = (async () =>
        h.spec.put(target, p.bundle, { path: p.path, size: p.size }, feed, {
          host: this.#host,
          signal: abort.signal,
        }))();
      // A put that stops early must not leave the host's write waiting.
      done.then(
        () => feed.stop(),
        (err: unknown) => feed.stop(err),
      );
      u = { feed, abort, done, next: 0, size: p.size };
      this.#uploads.set(p.upload, u);
    }
    const upload = u;
    const fail = async (err: Error): Promise<never> => {
      if (this.#uploads.delete(p.upload)) {
        upload.feed.fail(err);
        upload.abort.abort();
        await upload.done.catch(() => {});
      }
      throw err;
    };
    if (p.offset !== upload.next || upload.next + chunk.length > upload.size)
      return fail(
        new ProtocolError(
          Code.Conflict,
          "backup chunk out of order or past the file's size",
        ),
      );
    if (chunk.length > 0) {
      try {
        await upload.feed.push(chunk);
      } catch (err) {
        // The put stopped: its own error, or that it stopped reading.
        this.#uploads.delete(p.upload);
        upload.abort.abort();
        await upload.done;
        throw err;
      }
      upload.next += chunk.length;
    }
    if (!p.final) return {};
    if (upload.next !== upload.size)
      return fail(
        new ProtocolError(Code.Conflict, "backup file ended before its size"),
      );
    this.#uploads.delete(p.upload);
    upload.feed.end();
    await upload.done;
    return {};
  }

  async abort(p: BackupAbortParams): Promise<object> {
    const u = this.#uploads.get(p.upload);
    if (u !== undefined) {
      this.#uploads.delete(p.upload);
      u.feed.fail(new ProtocolError(Code.Cancelled, "backup upload aborted"));
      u.abort.abort();
      await u.done.catch(() => {});
    }
    return {};
  }

  async list(p: BackupListParams, ctx: Context): Promise<BackupListResult> {
    const h = this.#handler(p.target.type);
    const bundles = await h.spec.list(h.target(p.target), ctx);
    return { bundles: [...bundles] };
  }

  async files(p: BackupFilesParams, ctx: Context): Promise<BackupFilesResult> {
    const h = this.#handler(p.target.type);
    const files = await h.spec.files(h.target(p.target), p.bundle, ctx);
    return { files: files.map((f) => ({ path: f.path, size: f.size })) };
  }

  async stored(
    p: BackupStoredParams,
    ctx: Context,
  ): Promise<BackupStoredResult> {
    const h = this.#handler(p.target.type);
    if (h.spec.stored === undefined)
      throw new ProtocolError(
        Code.MethodNotFound,
        "no such method backup_destination.stored",
      );
    const stored = await h.spec.stored(h.target(p.target), ctx);
    return {
      stored: stored.map((s) => ({
        name: s.name,
        modified: s.modified.toISOString(),
      })),
    };
  }

  async delete(p: BackupDeleteParams, ctx: Context): Promise<object> {
    const h = this.#handler(p.target.type);
    if (h.spec.delete === undefined)
      throw new ProtocolError(
        Code.MethodNotFound,
        "no such method backup_destination.delete",
      );
    await h.spec.delete(h.target(p.target), p.bundle, p.path, ctx);
    return {};
  }

  async read(p: BackupReadParams, ctx: Context): Promise<BackupReadResult> {
    if (p.length <= 0 || p.length > MaxChunkBytes || p.offset < 0)
      throw new ProtocolError(
        Code.Invalid,
        "a read is 1 to MaxChunkBytes bytes from a non-negative offset",
      );
    const h = this.#handler(p.target.type);
    const got = await h.spec.read(
      h.target(p.target),
      p.bundle,
      p.path,
      p.offset,
      p.length,
      ctx,
    );
    return {
      ...(got.chunk.length > 0 ? { chunk: base64(got.chunk) } : {}),
      ...(got.eof ? { eof: true } : {}),
    };
  }
}
