// Artifact stores: the artifact provider protocol as
// protocol/artifactstore.Serve serves a storage.ArtifactBackend, reached
// through the test client as the host's artifactstore.Command reaches a
// provider. The cases mirror conformance.RunArtifacts, which the example
// package passes against the host's own client (integration
// TestTSShelfArtifacts); here they hold the SDK's side, with stores that
// lose a write, reuse an ID for the same bytes, keep no ownership marker or
// ignore another installation's claim as the negative controls.

import assert from "node:assert/strict";
import { createHash, randomBytes } from "node:crypto";
import { PassThrough } from "node:stream";
import { test } from "node:test";
import {
  type ArtifactBackend,
  ArtifactCode,
  ArtifactError,
  type ArtifactStore,
  ArtifactStoreChunk,
  type StoredArtifact,
  type StoredArtifactRef,
  serveArtifactProvider,
} from "./artifactstore.ts";
import { ProtocolError, OperationError } from "./errors.ts";
import { Conn } from "./jsonrpc.ts";
import {
  artifactCases,
  checkArtifactStore,
  testArtifactProvider,
} from "./testing.ts";

interface Defects {
  losing?: boolean;
  reusing?: boolean;
  unclaimed?: boolean;
  careless?: boolean;
}

interface Held {
  ref: StoredArtifactRef;
  content: Uint8Array;
  publishedAt: Date;
}

const sha256 = (b: Uint8Array) => createHash("sha256").update(b).digest("hex");
const invalid = () => new ArtifactError(ArtifactCode.Invalid);

/** A reference backend in memory: each location's artifacts, and who claimed it. Locations nest as paths. */
function reference(d: Defects = {}) {
  const stores = new Map<string, Map<string, Held>>();
  const owners = new Map<string, string>();
  const nests = (a: string, b: string) =>
    a === b || a.startsWith(`${b}/`) || b.startsWith(`${a}/`);
  const backend: ArtifactBackend = {
    open: (location) => {
      if (location === "") throw invalid();
      let held = stores.get(location);
      if (held === undefined) stores.set(location, (held = new Map()));
      const items = held;
      const checked = (ref: StoredArtifactRef): Held => {
        const h = items.get(ref.id);
        if (h === undefined) throw new ArtifactError(ArtifactCode.NotFound);
        if (
          h.ref.size !== ref.size ||
          h.ref.mediaType !== ref.mediaType ||
          (ref.sha256 !== undefined && ref.sha256 !== h.ref.sha256)
        )
          throw invalid();
        return h;
      };
      const publish = (h: Held) => {
        if (!d.losing) items.set(h.ref.id, h);
      };
      const store: ArtifactStore = {
        shared: false,
        create: (mediaType) => {
          const parts: Uint8Array[] = [];
          let state: "open" | "done" = "open";
          return {
            write: (chunk) => {
              if (state !== "open") throw invalid();
              parts.push(new Uint8Array(chunk));
            },
            commit: () => {
              if (state !== "open") throw invalid();
              state = "done";
              const content = new Uint8Array(Buffer.concat(parts));
              const digest = sha256(content);
              const twin = d.reusing
                ? [...items.values()].find((h) => h.ref.sha256 === digest)
                : undefined;
              const ref = twin?.ref ?? {
                id: randomBytes(16).toString("hex"),
                size: content.length,
                mediaType,
                sha256: digest,
              };
              publish({ ref, content, publishedAt: new Date() });
              return ref;
            },
            close: () => {
              if (state !== "open") throw invalid();
              state = "done";
            },
          };
        },
        open: (ref) => {
          const h = checked(ref);
          return (async function* () {
            yield h.content;
            if (sha256(h.content) !== h.ref.sha256)
              throw new ArtifactError(ArtifactCode.Corrupt);
          })();
        },
        delete: (ref) => {
          if (!items.has(ref.id)) return;
          checked(ref);
          items.delete(ref.id);
        },
        list: (after, limit) => {
          if (limit < 1 || limit > 1000) throw invalid();
          const out: StoredArtifact[] = [...items.values()]
            .filter((h) => h.ref.id > after)
            .sort((a, b) => (a.ref.id < b.ref.id ? -1 : 1))
            .slice(0, limit)
            .map((h) => ({ ref: h.ref, publishedAt: h.publishedAt }));
          return out;
        },
        import: async (ref, body) => {
          if (items.has(ref.id)) throw new ArtifactError(ArtifactCode.Conflict);
          const parts: Uint8Array[] = [];
          for await (const chunk of body) parts.push(chunk);
          const content = new Uint8Array(Buffer.concat(parts));
          const digest = sha256(content);
          if (
            content.length !== ref.size ||
            (ref.sha256 !== undefined && ref.sha256 !== digest)
          )
            throw new ArtifactError(ArtifactCode.Corrupt);
          publish({
            ref: { ...ref, sha256: digest },
            content,
            publishedAt: new Date(),
          });
        },
      };
      if (d.unclaimed) return store;
      const conflict = (installation: string) => {
        for (const [where, owner] of owners)
          if (nests(where, location) && owner !== installation) return owner;
        return undefined;
      };
      store.claim = ({ installation, takeOver }) => {
        if (installation === "") throw invalid();
        const other = conflict(installation);
        if (other !== undefined && !d.careless) {
          // A takeover replaces the claim on this location, never one
          // that only nests with it.
          if (!takeOver || owners.get(location) !== other)
            throw new ArtifactError(
              ArtifactCode.OwnedElsewhere,
              `installation ${other} owns the location`,
            );
        }
        owners.set(location, installation);
      };
      store.checkOwner = (installation) => {
        const owner = owners.get(location);
        if (owner !== undefined && owner !== installation)
          throw new ArtifactError(
            ArtifactCode.OwnedElsewhere,
            `installation ${owner} owns the location`,
          );
      };
      return store;
    },
  };
  return { backend, stores };
}

const fixture = (d: Defects = {}) => {
  let n = 0;
  return {
    provider: testArtifactProvider(reference(d).backend),
    location: () => `bucket/store-${++n}`,
    nested: (location: string) => `${location}/inner`,
  };
};

test("the reference store passes the shared artifact cases", async () => {
  await checkArtifactStore(fixture());
});

for (const [defect, fails] of [
  ["losing", "commit_returns_size_media_type_and_digest"],
  ["reusing", "identical_content_gets_a_new_id"],
  ["unclaimed", "a_claimed_location_refuses_another_installation"],
  ["careless", "a_claimed_location_refuses_another_installation"],
  ["careless", "a_nested_location_is_refused_to_another_installation"],
] as const) {
  test(`the ${defect} store fails ${fails}`, async () => {
    const c = artifactCases.find((c) => c.name === fails)!;
    await assert.rejects(c.check(fixture({ [defect]: true })));
  });
}

/** A raw connection to a provider serving backend, for the protocol's own edges. */
function raw(backend: ArtifactBackend) {
  const toProvider = new PassThrough();
  const fromProvider = new PassThrough();
  const served = serveArtifactProvider(backend, toProvider, fromProvider);
  const conn = new Conn(fromProvider, toProvider, () =>
    Promise.reject(new Error("unused")),
  );
  return {
    call: (method: string, p: unknown) =>
      conn.call(`artifactstore.${method}`, p),
    close: async () => {
      toProvider.end();
      await served.done;
    },
  };
}

const code = (c: string) => (e: unknown) =>
  (e instanceof ProtocolError || e instanceof OperationError) && e.code === c;

test("initialize comes first, once, at the protocol's version, and says whether the store is shared", async () => {
  const p = raw(reference().backend);
  await assert.rejects(p.call("list", { limit: 1 }), code("invalid"));
  await assert.rejects(
    p.call("initialize", { version: 2, location: "a" }),
    code("unsupported_protocol_version"),
  );
  assert.deepEqual(await p.call("initialize", { version: 1, location: "a" }), {
    version: 1,
    shared: false,
  });
  await assert.rejects(
    p.call("initialize", { version: 1, location: "a" }),
    code("invalid"),
  );
  await assert.rejects(p.call("read", { handle: "9" }), code("invalid"));
  await p.close();
});

test("a store with no ownership marker answers claim as method_not_found", async () => {
  const p = raw(reference({ unclaimed: true }).backend);
  await p.call("initialize", { version: 1, location: "a" });
  await assert.rejects(
    p.call("claim", { installation: "x" }),
    code("method_not_found"),
  );
  await p.close();
});

test("storage codes cross with fixed messages, but owned elsewhere names the conflict", async () => {
  const secret = "s3cr3t-content-detail";
  const backend: ArtifactBackend = {
    open: () => ({
      create: () => {
        throw new ArtifactError(ArtifactCode.Corrupt, secret);
      },
      open: () => {
        throw new Error(secret);
      },
      delete: () => {},
      list: () => [],
      import: async () => {},
      claim: () => {
        throw new ArtifactError(
          ArtifactCode.OwnedElsewhere,
          "installation abc owns the location",
        );
      },
      checkOwner: () => {},
    }),
  };
  const p = raw(backend);
  await p.call("initialize", { version: 1, location: "a" });
  await assert.rejects(p.call("create", { media_type: "x" }), (e) => {
    assert.ok(code(ArtifactCode.Corrupt)(e));
    assert.doesNotMatch(String(e), new RegExp(secret));
    return true;
  });
  await assert.rejects(
    p.call("open", { id: "1", size: 1, media_type: "x" }),
    (e) => {
      assert.ok(code("internal")(e));
      assert.doesNotMatch(String(e), new RegExp(secret));
      return true;
    },
  );
  await assert.rejects(p.call("claim", { installation: "x" }), (e) => {
    assert.ok(code(ArtifactCode.OwnedElsewhere)(e));
    assert.match(String(e), /installation abc owns the location/);
    return true;
  });
  await p.close();
});

test("a read never answers more than a chunk, and a large stored chunk is split", async () => {
  const big = new Uint8Array(ArtifactStoreChunk * 2 + 5).fill(7);
  const backend: ArtifactBackend = {
    open: () => ({
      create: () => {
        throw new Error("unused");
      },
      open: () =>
        (async function* () {
          yield new Uint8Array();
          yield big;
        })(),
      delete: () => {},
      list: () => [],
      import: async () => {},
    }),
  };
  const p = raw(backend);
  await p.call("initialize", { version: 1, location: "a" });
  const { handle } = (await p.call("open", {
    id: "1",
    size: big.length,
    media_type: "x",
  })) as { handle: string };
  const sizes: number[] = [];
  for (;;) {
    const r = (await p.call("read", { handle })) as {
      chunk?: string;
      eof?: boolean;
    };
    if (r.eof) break;
    sizes.push(Buffer.from(r.chunk ?? "", "base64").length);
  }
  assert.deepEqual(sizes, [ArtifactStoreChunk, ArtifactStoreChunk, 5]);
  await p.call("close_reader", { handle });
  await p.close();
});

test("closing the connection closes what the host left open, then the store", async () => {
  const closed: string[] = [];
  const backend: ArtifactBackend = {
    open: () => ({
      create: () => ({
        write: () => {},
        commit: () => {
          throw new Error("unused");
        },
        close: () => {
          closed.push("writer");
        },
      }),
      open: () =>
        (async function* () {
          try {
            yield new Uint8Array([1]);
            yield new Uint8Array([2]);
          } finally {
            closed.push("reader");
          }
        })(),
      delete: () => {},
      list: () => [],
      import: async (_ref, body) => {
        try {
          for await (const _ of body);
        } catch {
          closed.push("import");
          throw new Error("aborted");
        }
      },
      close: () => {
        closed.push("store");
      },
    }),
  };
  const p = raw(backend);
  await p.call("initialize", { version: 1, location: "a" });
  await p.call("create", { media_type: "x" });
  const { handle } = (await p.call("open", {
    id: "1",
    size: 2,
    media_type: "x",
  })) as { handle: string };
  await p.call("read", { handle });
  await p.call("import_begin", { id: "2", size: 1, media_type: "x" });
  await p.close();
  assert.deepEqual(closed.sort(), ["import", "reader", "store", "writer"]);
});
