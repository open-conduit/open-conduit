// Artifact stores: a storage.ArtifactBackend in its own process, as
// protocol/artifactstore.Serve runs one in Go, so an artifact store (an
// object store, anything else) can be written in TypeScript and named by
// the state directory's storage.json without changing Open Conduit.
//
//   import { serveArtifactStore } from "@open-conduit/sdk";
//   await serveArtifactStore(myBackend);
//
// This is not the extension protocol: the host starts the provider by the
// command storage.json names and speaks the artifact provider protocol
// (site/src/content/docs/architecture/artifact-providers.md) over its
// stdin and stdout. The host doesn't take a provider's word for content:
// it computes the size and digest of everything it writes and reads, and
// refuses what doesn't match its reference.

import { type Readable, Writable } from "node:stream";
import { Code, ProtocolError } from "./errors.ts";
import { Feed } from "./feed.ts";
import { Conn } from "./jsonrpc.ts";
import { type Infer, type Type, matches } from "./schema.ts";
import {
  ArtifactStoreCheckOwnerParams,
  ArtifactStoreChunkParams,
  ArtifactStoreClaimParams,
  ArtifactStoreCreateParams,
  ArtifactStoreHandle,
  ArtifactStoreInitializeParams,
  type ArtifactStoreInitializeResult,
  ArtifactStoreListParams,
  type ArtifactStoreListResult,
  type ArtifactStoreReadResult,
  ArtifactStoreRef,
} from "./wire.ts";

/** The artifact provider protocol's version (artifactstore.Version). */
export const ArtifactStoreVersion = 1;

/** The most content one artifact provider message carries (artifactstore.MaxChunk). */
export const ArtifactStoreChunk = 1 << 20;

/**
 * The codes a store refuses with (storage's errors, as artifactstore
 * encodes them): throw an ArtifactError with one.
 */
export const ArtifactCode = {
  /** storage.ErrNotFound: no such artifact, or not with that ref. */
  NotFound: Code.NotFound,
  /** storage.ErrConflict: an import of an ID the store already holds. */
  Conflict: Code.Conflict,
  /** storage.ErrInvalid: a request the store can't take. */
  Invalid: Code.Invalid,
  /** storage.ErrCorrupt: stored content doesn't match its ref. */
  Corrupt: "artifact_corrupt",
  /** storage.ErrInUse: another process holds the store. */
  InUse: "artifact_in_use",
  /** storage.ErrOwnedElsewhere: another installation owns the location. Its message crosses to the host. */
  OwnedElsewhere: "artifact_owned_elsewhere",
} as const;
export type ArtifactCode = (typeof ArtifactCode)[keyof typeof ArtifactCode];

const fixedMessage: Record<string, string> = {
  [ArtifactCode.NotFound]: "artifact not found",
  [ArtifactCode.Conflict]: "artifact already exists",
  [ArtifactCode.Invalid]: "invalid artifact request",
  [ArtifactCode.Corrupt]: "artifact content is corrupt",
  [ArtifactCode.InUse]: "artifact store is in use",
};

/**
 * A store's refusal, as one of ArtifactCode. Every code but
 * OwnedElsewhere crosses with a fixed message, so nothing the store says
 * about its content reaches the host's log; OwnedElsewhere's message names
 * the conflict for the operator, so it must not quote a secret. Anything
 * else thrown crosses as internal.
 */
export class ArtifactError extends Error {
  readonly code: ArtifactCode;
  constructor(code: ArtifactCode, message?: string) {
    super(message ?? fixedMessage[code] ?? code);
    this.name = "ArtifactError";
    this.code = code;
  }
}

/** An artifact's reference (storage.StoredArtifactRef): its ID, size, media type and content's SHA-256 in hex. */
export interface StoredArtifactRef {
  id: string;
  size: number;
  mediaType: string;
  sha256?: string;
}

/** One committed artifact, for collection (storage.StoredArtifact). */
export interface StoredArtifact {
  ref: StoredArtifactRef;
  publishedAt: Date;
}

/** Who claims a store's location (storage.Ownership). */
export interface Ownership {
  /** The claiming installation's ID. */
  installation: string;
  /** Replace another installation's claim: the operator forced a takeover. */
  takeOver?: boolean;
}

/**
 * Content being written (storage.ArtifactWriter). Nothing of it is read or
 * listed until commit, which publishes it under a new ID and returns its
 * ref, with the size and SHA-256 of what was written; close abandons it.
 * The host forgets the writer after either, so a second commit, or a
 * write or close after one, is refused before it reaches the writer.
 */
export interface ArtifactWriter {
  write(chunk: Uint8Array): void | Promise<void>;
  commit(): StoredArtifactRef | Promise<StoredArtifactRef>;
  close(): void | Promise<void>;
}

/**
 * An open store (storage.ArtifactStore). Its content is immutable once
 * committed. What is thrown crosses as an ArtifactError's code, and as
 * internal otherwise.
 */
export interface ArtifactStore {
  /** Starts content of mediaType. */
  create(mediaType: string): ArtifactWriter | Promise<ArtifactWriter>;
  /**
   * The content of ref, which must match the stored artifact's size and
   * media type (NotFound otherwise). Reading it to its end throws Corrupt
   * if the bytes don't match its size and digest; the host checks too.
   */
  open(
    ref: StoredArtifactRef,
  ): AsyncIterable<Uint8Array> | Promise<AsyncIterable<Uint8Array>>;
  /** Removes ref's artifact; one already gone is no error, one with a different ref is NotFound. */
  delete(ref: StoredArtifactRef): void | Promise<void>;
  /** Committed artifacts in ID order after after ("" for the first), at most limit. */
  list(
    after: string,
    limit: number,
  ): StoredArtifact[] | Promise<StoredArtifact[]>;
  /**
   * Publishes body as exactly ref, ID included, for a restore: Conflict if
   * the ID is taken, Corrupt (and nothing published) if body doesn't match
   * ref's size and digest. If body throws, nothing is published.
   */
  import(
    ref: StoredArtifactRef,
    body: AsyncIterable<Uint8Array>,
  ): void | Promise<void>;
  /** Releases the store, when the host closes the connection. */
  close?(): void | Promise<void>;
  /**
   * Whether another host can reach what the store holds
   * (storage.ArtifactReach): true for an object store, false for a
   * directory on this machine. Leave it out to make no claim.
   */
  shared?: boolean;
  /**
   * Records that o.installation owns the store's location
   * (storage.OwnedLocation.Claim): an ArtifactError OwnedElsewhere if
   * another installation does, unless o.takeOver, which replaces its
   * claim. The same installation claiming again succeeds. Without claim
   * and checkOwner the store keeps no ownership marker, and doctor warns
   * that nothing stops two installations sharing it.
   */
  claim?(o: Ownership): void | Promise<void>;
  /** Throws OwnedElsewhere if an installation other than installation has claimed the location. */
  checkOwner?(installation: string): void | Promise<void>;
}

/** Opens a store at a location, in the provider's own terms (storage.ArtifactBackend). */
export interface ArtifactBackend {
  open(
    location: string,
    signal: AbortSignal,
  ): ArtifactStore | Promise<ArtifactStore>;
}

const maxEmptyReads = 100;

function base64(b: Uint8Array): string {
  return Buffer.from(b.buffer, b.byteOffset, b.byteLength).toString("base64");
}

function fromBase64(s: string | null | undefined): Uint8Array {
  return s === undefined || s === null || s === ""
    ? new Uint8Array()
    : new Uint8Array(Buffer.from(s, "base64"));
}

function params<S extends Type<unknown>>(schema: S, raw: unknown): Infer<S> {
  const p = raw ?? {};
  if (!matches(schema, p))
    throw new ProtocolError(Code.Invalid, "malformed params");
  return p;
}

function fromWire(r: ArtifactStoreRef): StoredArtifactRef {
  return {
    id: r.id,
    size: r.size,
    mediaType: r.media_type,
    ...(r.sha256 ? { sha256: r.sha256 } : {}),
  };
}

function toWire(r: StoredArtifactRef): ArtifactStoreRef {
  return {
    id: r.id,
    size: r.size,
    media_type: r.mediaType,
    ...(r.sha256 ? { sha256: r.sha256 } : {}),
  };
}

/** A storage error with a code that survives the wire (artifactstore's encodeError). */
function encode(err: unknown): unknown {
  if (err instanceof ArtifactError)
    return new ProtocolError(
      err.code,
      err.code === ArtifactCode.OwnedElsewhere
        ? err.message
        : (fixedMessage[err.code] ?? err.code),
    );
  return err;
}

/** An open reader: what is left of the chunk the store last gave, and the error or end that follows. */
class Reader {
  readonly #it: AsyncIterator<Uint8Array>;
  #rest: Uint8Array = new Uint8Array();
  #ended = false;
  #err: unknown;
  constructor(it: AsyncIterator<Uint8Array>) {
    this.#it = it;
  }
  async read(): Promise<ArtifactStoreReadResult> {
    for (let empty = 0; this.#rest.length === 0; empty++) {
      if (this.#err !== undefined) throw this.#err;
      if (this.#ended) return { eof: true };
      if (empty === maxEmptyReads)
        throw new ProtocolError(Code.Internal, "the reader made no progress");
      try {
        const r = await this.#it.next();
        if (r.done) this.#ended = true;
        else this.#rest = r.value;
      } catch (err) {
        this.#err = encode(err);
      }
    }
    const out = this.#rest.subarray(0, ArtifactStoreChunk);
    this.#rest = this.#rest.subarray(out.length);
    return { chunk: base64(out) };
  }
  async close(): Promise<void> {
    await this.#it.return?.();
  }
}

interface Import {
  feed: Feed;
  done: Promise<void>;
}

/** One connection's provider: the store it opened and the handles the host holds. */
class ArtifactServer {
  readonly #backend: ArtifactBackend;
  readonly #abort = new AbortController();
  #store: ArtifactStore | undefined;
  #opening = false;
  #next = 0;
  readonly #writers = new Map<string, ArtifactWriter>();
  readonly #readers = new Map<string, Reader>();
  readonly #imports = new Map<string, Import>();

  constructor(backend: ArtifactBackend) {
    this.#backend = backend;
  }

  #id(): string {
    return String(++this.#next);
  }

  async handle(method: string, raw: unknown): Promise<unknown> {
    try {
      return await this.#serve(method, raw);
    } catch (err) {
      throw encode(err);
    }
  }

  async #serve(method: string, raw: unknown): Promise<unknown> {
    if (method === "artifactstore.initialize") {
      const p = params(ArtifactStoreInitializeParams, raw);
      if (p.version !== ArtifactStoreVersion)
        throw new ProtocolError(
          Code.UnsupportedVersion,
          "unsupported artifact provider version",
        );
      if (this.#store !== undefined || this.#opening)
        throw new ProtocolError(
          Code.Invalid,
          "provider is already initialized",
        );
      this.#opening = true;
      try {
        // The store outlives this request.
        this.#store = await this.#backend.open(p.location, this.#abort.signal);
      } finally {
        this.#opening = false;
      }
      const out: ArtifactStoreInitializeResult = {
        version: ArtifactStoreVersion,
      };
      if (typeof this.#store.shared === "boolean")
        out.shared = this.#store.shared;
      return out;
    }
    const store = this.#store;
    if (store === undefined)
      throw new ProtocolError(Code.Invalid, "provider is not initialized");
    switch (method) {
      case "artifactstore.claim": {
        const p = params(ArtifactStoreClaimParams, raw);
        if (store.claim === undefined || store.checkOwner === undefined)
          throw new ProtocolError(
            Code.MethodNotFound,
            "the store keeps no ownership marker",
          );
        await store.claim({
          installation: p.installation,
          ...(p.take_over ? { takeOver: true } : {}),
        });
        return {};
      }
      case "artifactstore.check_owner": {
        const p = params(ArtifactStoreCheckOwnerParams, raw);
        if (store.claim === undefined || store.checkOwner === undefined)
          throw new ProtocolError(
            Code.MethodNotFound,
            "the store keeps no ownership marker",
          );
        await store.checkOwner(p.installation);
        return {};
      }
      case "artifactstore.create": {
        const p = params(ArtifactStoreCreateParams, raw);
        const w = await store.create(p.media_type);
        const id = this.#id();
        this.#writers.set(id, w);
        return { handle: id };
      }
      case "artifactstore.write": {
        const p = params(ArtifactStoreChunkParams, raw);
        await this.#writer(p.handle, false).write(fromBase64(p.chunk));
        return {};
      }
      case "artifactstore.commit": {
        const p = params(ArtifactStoreHandle, raw);
        return toWire(await this.#writer(p.handle, true).commit());
      }
      case "artifactstore.abort": {
        const p = params(ArtifactStoreHandle, raw);
        await this.#writer(p.handle, true).close();
        return {};
      }
      case "artifactstore.open": {
        const p = params(ArtifactStoreRef, raw);
        const body = await store.open(fromWire(p));
        const id = this.#id();
        this.#readers.set(id, new Reader(body[Symbol.asyncIterator]()));
        return { handle: id };
      }
      case "artifactstore.read": {
        const p = params(ArtifactStoreHandle, raw);
        const r = this.#readers.get(p.handle);
        if (r === undefined)
          throw new ProtocolError(Code.Invalid, "unknown reader");
        return r.read();
      }
      case "artifactstore.close_reader": {
        const p = params(ArtifactStoreHandle, raw);
        const r = this.#readers.get(p.handle);
        this.#readers.delete(p.handle);
        if (r === undefined)
          throw new ProtocolError(Code.Invalid, "unknown reader");
        await r.close();
        return {};
      }
      case "artifactstore.delete": {
        const p = params(ArtifactStoreRef, raw);
        await store.delete(fromWire(p));
        return {};
      }
      case "artifactstore.list": {
        const p = params(ArtifactStoreListParams, raw);
        const items = await store.list(p.after ?? "", p.limit);
        const out: ArtifactStoreListResult = {
          items: items.map((it) => ({
            ref: toWire(it.ref),
            published_at: it.publishedAt.toISOString(),
          })),
        };
        return out;
      }
      case "artifactstore.import_begin": {
        const p = params(ArtifactStoreRef, raw);
        const feed = new Feed();
        const done = (async () => store.import(fromWire(p), feed))();
        // A write still in flight gets the import's own answer.
        done.then(
          () => feed.stop(),
          (err: unknown) => feed.stop(encode(err)),
        );
        const id = this.#id();
        this.#imports.set(id, { feed, done });
        return { handle: id };
      }
      case "artifactstore.import_write": {
        const p = params(ArtifactStoreChunkParams, raw);
        const imp = this.#imports.get(p.handle);
        if (imp === undefined)
          throw new ProtocolError(Code.Invalid, "unknown import");
        const chunk = fromBase64(p.chunk);
        if (chunk.length > 0) await imp.feed.push(chunk);
        return {};
      }
      case "artifactstore.import_finish":
      case "artifactstore.import_abort": {
        const p = params(ArtifactStoreHandle, raw);
        const imp = this.#imports.get(p.handle);
        this.#imports.delete(p.handle);
        if (imp === undefined)
          throw new ProtocolError(Code.Invalid, "unknown import");
        if (method === "artifactstore.import_abort") {
          imp.feed.fail(new Error("artifact provider: import aborted"));
          await imp.done.catch(() => {});
          return {};
        }
        imp.feed.end();
        await imp.done;
        return {};
      }
    }
    throw new ProtocolError(Code.MethodNotFound, "unknown method");
  }

  #writer(id: string, end: boolean): ArtifactWriter {
    const w = this.#writers.get(id);
    if (w === undefined)
      throw new ProtocolError(Code.Invalid, "unknown writer");
    if (end) this.#writers.delete(id);
    return w;
  }

  /** Closes whatever the host left open, then the store. */
  async shutdown(): Promise<void> {
    this.#abort.abort();
    const pending: Promise<unknown>[] = [];
    for (const w of this.#writers.values())
      pending.push(Promise.resolve().then(() => w.close()));
    for (const r of this.#readers.values()) pending.push(r.close());
    for (const i of this.#imports.values()) {
      i.feed.fail(new Error("artifact provider: import aborted"));
      pending.push(i.done);
    }
    this.#writers.clear();
    this.#readers.clear();
    this.#imports.clear();
    await Promise.allSettled(pending);
    await Promise.resolve()
      .then(() => this.#store?.close?.())
      .catch(() => {});
  }
}

/** A provider serving one connection. */
export interface ArtifactProvider {
  /** Resolves once the host has closed the connection and everything it left open is closed. */
  done: Promise<void>;
  /** Ends the connection. */
  close(): void;
}

/**
 * Serves backend as an artifact provider on input and output (tests pass a
 * pair of in-memory streams) until the host closes the connection, then
 * closes whatever the host left open and the store.
 */
export function serveArtifactProvider(
  backend: ArtifactBackend,
  input: Readable,
  output: Writable,
): ArtifactProvider {
  const server = new ArtifactServer(backend);
  const conn = new Conn(input, output, (method, raw) =>
    server.handle(method, raw),
  );
  return {
    done: conn.done.then(() => server.shutdown()),
    close: () => conn.close(),
  };
}

/**
 * The entry point of an artifact provider executable: serves backend on
 * stdin and stdout until the host closes stdin, then exits. stdout carries
 * the protocol, so console output goes to stderr, the provider's log.
 */
export async function serveArtifactStore(
  backend: ArtifactBackend,
): Promise<void> {
  const stdout = process.stdout;
  const protocolWrite = stdout.write.bind(stdout);
  stdout.write = process.stderr.write.bind(process.stderr);
  const out = new Writable({
    write(chunk, _encoding, done) {
      protocolWrite(chunk, done);
    },
  });
  await serveArtifactProvider(backend, process.stdin, out).done;
  process.exit(0);
}
