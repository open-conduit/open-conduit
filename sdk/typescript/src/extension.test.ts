// The SDK served over an in-memory stream pair, with a Conn standing in for
// the host. No process, no network, no clock.

import assert from "node:assert/strict";
import { PassThrough } from "node:stream";
import { test } from "node:test";
import {
  CancelledError,
  Code,
  ConfigError,
  OperationError,
  ProtocolError,
  pointer,
} from "./errors.ts";
import { extension, type Extension } from "./extension.ts";
import { type EventsQuery, type Host, text } from "./host.ts";
import { Conn, type Handler } from "./jsonrpc.ts";
import { type Infer, type Type, matches, t } from "./schema.ts";
import {
  InitializeResult,
  KVCommitParams,
  KVGetParams,
  StateParams,
} from "./wire.ts";

/** Decodes what the fake host receives, failing the test when it is malformed. */
function decode<S extends Type<unknown>>(schema: S, value: unknown): Infer<S> {
  assert.ok(matches(schema, value), `malformed: ${JSON.stringify(value)}`);
  return value;
}

const authority = {
  scope_id: "s1",
  work_id: "w1",
  execution_id: "e1",
  lease: { execution_id: "e1", owner: "o", epoch: 1 },
  expires_at: "2026-11-01T13:00:00Z",
};

/** Serves ext and returns the host side's connection. */
function connect(
  ext: Extension,
  hostHandler: Handler = async (m) => {
    throw new ProtocolError(Code.MethodNotFound, m);
  },
) {
  const toExt = new PassThrough();
  const fromExt = new PassThrough();
  const server = ext.serve(toExt, fromExt);
  const host = new Conn(fromExt, toExt, hostHandler);
  return { server, host, end: () => toExt.end() };
}

async function ready(ext: Extension, hostHandler?: Handler) {
  const c = connect(ext, hostHandler);
  await c.host.call("initialize", {
    protocol_versions: [1],
    host: { name: "test", version: "0" },
    state_dir: "/state",
  });
  return c;
}

/** Runs fn and returns what it wrote to stderr, the extension's log. */
async function logged(fn: () => Promise<void>): Promise<string> {
  let out = "";
  const write = process.stderr.write;
  process.stderr.write = ((chunk: string | Uint8Array) => {
    out += String(chunk);
    return true;
  }) as typeof process.stderr.write;
  try {
    await fn();
  } finally {
    process.stderr.write = write;
  }
  return out;
}

/** An extension whose one operation does what fn does. */
function throwing(fn: (signal: AbortSignal) => unknown): Extension {
  return extension("acme", { version: "0.1.0" }).operation("acme.do", {
    input: t.object({}),
    handler: async (_, { signal }) => {
      await fn(signal);
      return {};
    },
  });
}

const callDo = {
  operation: "acme.do",
  authority,
  request_id: "r1",
  input: { schema: "acme.do.input.v1", data: {} },
};

test("an unexpected error is one line in the extension's log, and the caller hears only internal", async () => {
  const cases: [string, unknown, string][] = [
    ["an Error", new Error("upstream said no"), "upstream said no"],
    [
      "an Error with a cause",
      new TypeError("fetch failed", { cause: new Error("ECONNREFUSED") }),
      "fetch failed: ECONNREFUSED",
    ],
    ["a message of several lines", new Error("one\n  two\n"), "one two"],
    ["a string", "just text", "just text"],
    [
      "a value with no text",
      Object.create(null),
      "a thrown value with no text",
    ],
  ];
  for (const [name, thrown, reason] of cases) {
    const c = await ready(
      throwing(() => {
        throw thrown;
      }),
    );
    const log = await logged(() =>
      assert.rejects(
        c.host.call("operation.call", callDo),
        (e: unknown) =>
          e instanceof ProtocolError &&
          e.code === Code.Internal &&
          e.detail === "internal error",
        name,
      ),
    );
    const m =
      /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z) open-conduit extension: operation\.call failed: (.*)\n$/.exec(
        log,
      );
    assert.ok(m, `${name}: ${JSON.stringify(log)}`);
    assert.equal(m[2], reason, name);
    c.end();
  }
});

test("a refusal and a cancelled call write nothing to the extension's log", async () => {
  for (const code of ["already_merged", "internal"]) {
    const c = await ready(
      throwing(() => {
        throw new OperationError(code, "no");
      }),
    );
    const log = await logged(() =>
      assert.rejects(c.host.call("operation.call", callDo), OperationError),
    );
    assert.equal(log, "", code);
    c.end();
  }

  let started!: () => void;
  const running = new Promise<void>((r) => (started = r));
  let stopped!: () => void;
  const threw = new Promise<void>((r) => (stopped = r));
  const c = await ready(
    throwing(async (signal) => {
      started();
      await new Promise<void>((r) =>
        signal.addEventListener("abort", () => r()),
      );
      stopped();
      throw new Error("gave up half way");
    }),
  );
  const log = await logged(async () => {
    const abort = new AbortController();
    const call = c.host.call("operation.call", callDo, abort.signal);
    await running;
    abort.abort();
    await assert.rejects(call, CancelledError);
    await threw;
    // The handler's error reaches the connection in the turns after it.
    await new Promise((r) => setImmediate(r));
  });
  assert.equal(log, "");
  c.end();
});

const forecastInput = t.object({
  city: t.string({ description: "The city, by name." }),
  days: t.optional(t.integer()),
  units: t.optional(t.enum(["metric", "imperial"])),
});

function weather(): Extension {
  return extension("weather", { version: "0.1.0", summary: "Forecasts." })
    .operation("weather.forecast", {
      input: forecastInput,
      summary: "Forecast a city's weather.",
      guidance: "Call it before planning anything outdoors.",
      handler: ({ city, days }) => {
        if (city === "atlantis")
          throw new OperationError("unknown_city", `no forecast for ${city}`);
        return { city, days: days ?? 1 };
      },
    })
    .check("weather", () => "ok");
}

test("an operation says what a call does in a person's words", () => {
  const ext = extension("acme", { version: "0.1.0" }).operation("acme.deploy", {
    input: t.object({ env: t.string() }),
    wants: "deploy to {env}",
    handler: () => ({}),
  });
  assert.equal(ext.manifest.provides.operations?.[0]?.wants, "deploy to {env}");
});

test("an operation declares the events it answers", () => {
  const ext = extension("acme", { version: "0.1.0" }).operation("acme.reply", {
    input: t.object({ text: t.string() }),
    answers: ["acme.message"],
    handler: () => ({}),
  });
  assert.deepEqual(ext.manifest.provides.operations?.[0]?.answers, [
    "acme.message",
  ]);
});

test("an operation declares the capability it serves", () => {
  const ext = extension("acme", { version: "0.1.0" }).operation(
    "acme.git.credential",
    {
      input: t.object({ host: t.string() }),
      serves: "git.credential",
      handler: () => ({}),
    },
  );
  assert.equal(ext.manifest.provides.operations?.[0]?.serves, "git.credential");
  assert.equal(ext.manifest.provides.operations?.[0]?.read_only, undefined);
  ext.operation("acme.git.read", {
    input: t.object({ host: t.string() }),
    serves: "git.credential",
    readOnly: true,
    handler: () => ({}),
  });
  assert.equal(ext.manifest.provides.operations?.[1]?.read_only, true);
  assert.throws(
    () =>
      ext.operation("acme.read", {
        input: t.object({}),
        readOnly: true,
        handler: () => ({}),
      }),
    /only an operation that serves a capability is read-only/,
  );
});

test("the manifest is derived from the registrations", () => {
  assert.deepEqual(weather().manifest, {
    protocol: [1],
    name: "weather",
    version: "0.1.0",
    summary: "Forecasts.",
    command: ["weather-extension"],
    provides: {
      operations: [
        {
          name: "weather.forecast",
          kind: "handler",
          summary: "Forecast a city's weather.",
          guidance: "Call it before planning anything outdoors.",
          input: {
            type: "object",
            properties: {
              city: { type: "string", description: "The city, by name." },
              days: { type: "integer" },
              units: { type: "string", enum: ["metric", "imperial"] },
            },
            additionalProperties: false,
            required: ["city"],
          },
        },
      ],
      checks: [{ name: "weather" }],
    },
  });
});

test("the handler's input type comes from the schema", () => {
  type In = Infer<typeof forecastInput>;
  const ok: In = { city: "london", units: "metric" };
  // @ts-expect-error city is required
  const missing: In = { days: 2 };
  // @ts-expect-error units is one of the enum's strings
  const wrong: In = { city: "london", units: "kelvin" };
  assert.ok(ok && missing && wrong);
});

test("initialize negotiates a version and returns the manifest", async () => {
  const ext = weather();
  const { host, end } = connect(ext);
  const out = decode(
    InitializeResult,
    await host.call("initialize", {
      protocol_versions: [1, 2],
      host: { name: "t", version: "0" },
      state_dir: "/s",
    }),
  );
  assert.equal(out.protocol_version, 1);
  assert.deepEqual(out.manifest, ext.manifest);
  end();
});

test("initialize refuses a host that speaks no version the extension does", async () => {
  const { host, end } = connect(weather());
  await assert.rejects(
    host.call("initialize", {
      protocol_versions: [99],
      host: { name: "t", version: "0" },
      state_dir: "",
    }),
    (e: unknown) =>
      e instanceof ProtocolError && e.code === Code.UnsupportedVersion,
  );
  end();
});

test("a request before initialize is refused", async () => {
  const { host, end } = connect(weather());
  await assert.rejects(
    host.call("check.run", { check: "weather", config: {} }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Invalid,
  );
  end();
});

test("an unknown method is method_not_found and the connection stays usable", async () => {
  const { host, end } = await ready(weather());
  await assert.rejects(
    host.call("executor.run", {}),
    (e: unknown) =>
      e instanceof ProtocolError && e.code === Code.MethodNotFound,
  );
  assert.deepEqual(
    await host.call("check.run", { check: "weather", config: {} }),
    { ok: true, detail: "ok" },
  );
  end();
});

test("after shutdown requests are shutting_down", async () => {
  const { host, end } = await ready(weather());
  await host.call("shutdown", {});
  await assert.rejects(
    host.call("check.run", { check: "weather", config: {} }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.ShuttingDown,
  );
  end();
});

test("the connection ends when the host closes stdin", async () => {
  const { server, end } = await ready(weather());
  end();
  await server.done;
});

test("an operation call decodes its input and sends its output", async () => {
  const { host, end } = await ready(weather());
  const out = await host.call("operation.call", {
    operation: "weather.forecast",
    authority,
    input: {
      schema: "weather.forecast.request.v1",
      data: { city: "london", days: 3 },
    },
  });
  assert.deepEqual(out, {
    output: {
      schema: "weather.forecast.v1",
      data: { city: "london", days: 3 },
    },
  });
  end();
});

test("a malformed input is refused with bad_request before the handler runs", async () => {
  const { host, end } = await ready(weather());
  const cases: [unknown, string][] = [
    [{}, 'weather.forecast: missing field "city"'],
    [{ city: "london", wind: true }, 'weather.forecast: unknown field "wind"'],
    [
      { city: 7 },
      'weather.forecast: field "city" has the wrong type (got a JSON number)',
    ],
    [
      { city: "london", days: 1.5 },
      'weather.forecast: field "days" has the wrong type (got a JSON number)',
    ],
    [
      { city: "london", units: "kelvin" },
      'weather.forecast: field "units" must be one of "metric", "imperial"',
    ],
    [[1], "weather.forecast: the input must be a JSON object"],
  ];
  for (const [data, message] of cases) {
    await assert.rejects(
      host.call("operation.call", {
        operation: "weather.forecast",
        authority,
        input: { data },
      }),
      (e: unknown) =>
        e instanceof OperationError &&
        e.code === "bad_request" &&
        e.message === message,
      JSON.stringify(data),
    );
  }
  end();
});

test("an OperationError keeps a code the protocol also has", async () => {
  const codes = [
    Code.NotFound,
    Code.Undeclared,
    Code.Unsupported,
    Code.MethodNotFound,
    Code.Cancelled,
    Code.NoCapacity,
    Code.Internal,
  ];
  const ext = weather().operation("weather.refuse", {
    input: t.object({ code: t.string() }),
    handler: ({ code }) => {
      throw new OperationError(code, "no such city");
    },
  });
  const { host, end } = await ready(ext);
  for (const code of codes) {
    await assert.rejects(
      host.call("operation.call", {
        operation: "weather.refuse",
        authority,
        input: { data: { code } },
      }),
      (e: unknown) =>
        e instanceof OperationError &&
        e.code === code &&
        e.message === "no such city",
      code,
    );
  }
  end();
});

test("an OperationError reaches the caller verbatim and anything else is internal", async () => {
  const ext = weather().operation("weather.broken", {
    input: t.object({}),
    handler: () => {
      throw new Error("secret detail");
    },
  });
  const { host, end } = await ready(ext);
  await assert.rejects(
    host.call("operation.call", {
      operation: "weather.forecast",
      authority,
      input: { data: { city: "atlantis" } },
    }),
    (e: unknown) =>
      e instanceof OperationError &&
      e.code === "unknown_city" &&
      e.message === "no forecast for atlantis",
  );
  await assert.rejects(
    host.call("operation.call", {
      operation: "weather.broken",
      authority,
      input: {},
    }),
    (e: unknown) =>
      e instanceof ProtocolError &&
      e.code === Code.Internal &&
      !e.message.includes("secret"),
  );
  end();
});

test("an undeclared operation is refused", async () => {
  const { host, end } = await ready(weather());
  await assert.rejects(
    host.call("operation.call", {
      operation: "weather.nope",
      authority,
      input: {},
    }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Undeclared,
  );
  await assert.rejects(
    host.call("operation.wait", {
      operation: "weather.forecast",
      authority,
      input: {},
    }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Undeclared,
  );
  end();
});

test("a handler calls the host while it serves", async () => {
  const kv = new Map<string, { value: string; version: string }>();
  const calls: string[] = [];
  const hostHandler: Handler = async (method, params) => {
    calls.push(method);
    switch (method) {
      case "kv.get": {
        const p = decode(KVGetParams, params);
        const e = kv.get(`${p.namespace}/${p.key}`);
        return e === undefined
          ? { found: false, entry: { key: "", value: null, version: "" } }
          : { found: true, entry: { key: p.key, ...e } };
      }
      case "kv.commit": {
        const p = decode(KVCommitParams, params);
        for (const c of p.checks ?? []) {
          const e = kv.get(`${c.namespace}/${c.key}`);
          if (c.absent ? e !== undefined : e?.version !== c.version)
            throw new ProtocolError(Code.Conflict, "conflict");
        }
        for (const put of p.puts ?? [])
          kv.set(`${put.namespace}/${put.key}`, {
            value: put.value,
            version: `v${kv.size + 1}`,
          });
        return {};
      }
      case "secret.resolve":
        return { values: { token: "t0ken" } };
    }
    throw new ProtocolError(Code.MethodNotFound, method);
  };
  const ext = extension("counter", { version: "1.0.0" }).operation(
    "counter.bump",
    {
      input: t.object({ name: t.string() }),
      handler: async ({ name }, { host, authority }) => {
        await host.update("counter.counts", name, (old) =>
          String(Number(old === undefined ? "0" : text(old)) + 1),
        );
        const entry = await host.get("counter.counts", name);
        const secrets = await host.secrets(authority.scope_id, ["token"]);
        return {
          count: entry === undefined ? 0 : Number(text(entry.value)),
          token: secrets.token,
        };
      },
    },
  );
  const { host, end } = await ready(ext, hostHandler);
  await host.call("operation.call", {
    operation: "counter.bump",
    authority,
    input: { data: { name: "a" } },
  });
  const out = await host.call("operation.call", {
    operation: "counter.bump",
    authority,
    input: { data: { name: "a" } },
  });
  assert.deepEqual(out, {
    output: { schema: "counter.bump.v1", data: { count: 2, token: "t0ken" } },
  });
  assert.equal(
    Buffer.from(kv.get("counter.counts/a")?.value ?? "", "base64").toString(),
    "2",
  );
  assert.deepEqual(calls.slice(0, 2), ["kv.get", "kv.commit"]);
  end();
});

test("Work is read by query, a page at a time, not as every Work ever made", async () => {
  const asked: StateParams[] = [];
  const works = Array.from({ length: 1001 }, (_, i) => ({
    id: `w${String(i).padStart(4, "0")}`,
    kind: "acme.job",
    scope_id: "s1",
    state: "running",
    correlation_keys: null,
    context: { schema: "acme.v1", data: {} },
    revision: 1,
    created_at: "2026-11-20T10:00:00.000000001Z",
    updated_at: `2026-11-20T10:00:00.${String(i).padStart(9, "0")}Z`,
  }));
  const hostHandler: Handler = async (method, params) => {
    if (method !== "state.works")
      throw new ProtocolError(Code.MethodNotFound, method);
    const p = decode(StateParams, params);
    asked.push(p);
    const from =
      p.cursor === undefined
        ? 0
        : works.findIndex((w) => w.id === p.cursor?.id) + 1;
    return works.slice(from, from + (p.limit ?? works.length));
  };
  const ext = extension("acme", { version: "1.0.0" }).operation("acme.live", {
    input: t.object({}),
    handler: async (_, { host }) => {
      const got = await host.queryWorks({
        scopeId: "s1",
        states: ["ready", "running", "waiting"],
        order: "updated",
      });
      return { count: got.length, last: got[got.length - 1]?.id ?? "" };
    },
  });
  const { host, end } = await ready(ext, hostHandler);
  const out = await host.call("operation.call", {
    operation: "acme.live",
    authority,
    input: { data: {} },
  });
  assert.deepEqual(out, {
    output: { schema: "acme.live.v1", data: { count: 1001, last: "w1000" } },
  });
  const query = {
    scope_id: "s1",
    states: ["ready", "running", "waiting"],
    order: "updated",
    paged: true,
  };
  assert.deepEqual(asked, [
    { ...query, limit: 1000 },
    {
      ...query,
      cursor: { at: "2026-11-20T10:00:00.000000999Z", id: "w0999" },
      limit: 1000,
    },
  ]);
  end();
});

test("Work is read by the start of a key, and an older host's is sifted", async () => {
  const works = Array.from({ length: 1500 }, (_, i) => ({
    id: `w${String(i).padStart(4, "0")}`,
    kind: "acme.job",
    scope_id: "s1",
    state: "ready",
    correlation_keys: [
      {
        source: i === 7 ? "other" : "acme",
        external_id: i === 7 || i === 1200 ? "channel/C1/x" : "channel/C2/x",
      },
    ],
    context: { schema: "acme.v1", data: {} },
    revision: 1,
    created_at: `2026-11-20T10:00:00.${String(i).padStart(9, "0")}Z`,
    updated_at: "2026-11-20T10:00:00Z",
  }));
  let older = false;
  let sent = 0;
  const hostHandler: Handler = async (method, params) => {
    if (method !== "state.works")
      throw new ProtocolError(Code.MethodNotFound, method);
    const p = decode(StateParams, params);
    assert.deepEqual(p.key_prefix, {
      source: "acme",
      external_id: "channel/C1/",
    });
    const page = works
      .filter((w) => older || w.id === "w1200")
      .filter((w) => p.cursor === undefined || w.id > p.cursor.id)
      .slice(0, p.limit);
    sent += page.length;
    return page;
  };
  const ext = extension("acme", { version: "1.0.0" }).operation(
    "acme.channel",
    {
      input: t.object({}),
      handler: async (_, { host }) => ({
        ids: (
          await host.queryWorks({
            keyPrefix: { source: "acme", external_id: "channel/C1/" },
          })
        ).map((w) => w.id),
      }),
    },
  );
  for (older of [false, true]) {
    sent = 0;
    const { host, end } = await ready(ext, hostHandler);
    const out = await host.call("operation.call", {
      operation: "acme.channel",
      authority,
      input: { data: {} },
    });
    assert.deepEqual(out, {
      output: { schema: "acme.channel.v1", data: { ids: ["w1200"] } },
    });
    assert.equal(sent, older ? 1500 : 1);
    end();
  }
});

test("a query's events are the host's to pick, and an older host's whole log is sifted", async () => {
  const log = Array.from({ length: 2500 }, (_, i) => {
    const wanted = i === 3 || i === 1200 || i === 2400;
    return {
      event: {
        id: `e${i}`,
        type: wanted ? "acme.wanted" : "acme.other",
        source: i === 2400 ? "acme/two" : "acme/one",
        correlation_key: { source: "acme", external_id: wanted ? "k" : "x" },
      },
      sequence: i + 1,
      routed: true,
      scope_id: i === 1200 ? "s2" : "s1",
    };
  });
  let older = false;
  let sent = 0;
  const hostHandler: Handler = async (method, params) => {
    if (method !== "state.events")
      throw new ProtocolError(Code.MethodNotFound, method);
    const p = decode(StateParams, params);
    const page = log
      .filter(
        (e) =>
          e.sequence > (p.after ?? 0) &&
          (older ||
            ((!p.type || e.event.type === p.type) &&
              (!p.source || e.event.source === p.source) &&
              (!p.scopes || p.scopes.includes(e.scope_id)) &&
              (!p.correlation ||
                e.event.correlation_key.external_id ===
                  p.correlation.external_id))),
      )
      .slice(0, p.limit ?? 1000);
    sent += page.length;
    return page;
  };
  const queries: [EventsQuery, string[]][] = [
    [{ type: "acme.wanted" }, ["e3", "e1200", "e2400"]],
    [{ type: "acme.wanted", limit: 2 }, ["e3", "e1200"]],
    [{ type: "acme.wanted", after: 4, scopes: ["s1"] }, ["e2400"]],
    [{ source: "acme/two" }, ["e2400"]],
    [{ scopes: ["s2"] }, ["e1200"]],
    [{ scopes: [] }, []],
    [
      { correlation: { source: "acme", external_id: "k" } },
      ["e3", "e1200", "e2400"],
    ],
  ];
  const ext = extension("acme", { version: "1.0.0" }).operation("acme.query", {
    input: t.object({ n: t.integer() }),
    handler: async ({ n }, { host }) => ({
      ids: (await host.events(queries[n]![0])).map((e) => e.event.id),
      page: (await host.events(10, 5)).length,
    }),
  });
  const { host, end } = await ready(ext, hostHandler);
  for (older of [false, true]) {
    for (const [n, [query, ids]] of queries.entries()) {
      sent = 0;
      const out = await host.call("operation.call", {
        operation: "acme.query",
        authority,
        input: { data: { n } },
      });
      const what = `${JSON.stringify(query)}, older host ${older}`;
      assert.deepEqual(
        out,
        { output: { schema: "acme.query.v1", data: { ids, page: 5 } } },
        what,
      );
      if (!older) assert.equal(sent, ids.length + 5, what);
    }
  }
  end();
});

test("a Work's events are read with state.work_events, not a scan of the log", async () => {
  const asked: StateParams[] = [];
  const hostHandler: Handler = async (method, params) => {
    if (method !== "state.work_events")
      throw new ProtocolError(Code.MethodNotFound, method);
    asked.push(decode(StateParams, params));
    return [
      {
        event: { id: "e2", type: "acme.thing.changed", work_id: "w1" },
        sequence: 7,
        routed: true,
        scope_id: "s1",
      },
    ];
  };
  const ext = extension("acme", { version: "1.0.0" }).operation(
    "acme.history",
    {
      input: t.object({}),
      handler: async (_, { host }) => {
        const events = await host.workEvents("w1", 3, 10);
        const none = await host.workEvents("");
        return { ids: events.map((e) => e.event.id), none: none.length };
      },
    },
  );
  const { host, end } = await ready(ext, hostHandler);
  const out = await host.call("operation.call", {
    operation: "acme.history",
    authority,
    input: { data: {} },
  });
  assert.deepEqual(out, {
    output: { schema: "acme.history.v1", data: { ids: ["e2"], none: 0 } },
  });
  assert.deepEqual(asked, [{ id: "w1", after: 3, limit: 10, paged: true }]);
  end();
});

test("a page cut short by its size is not the end", async () => {
  // Three rows to a page, whatever is asked for, as when they are large.
  const cut = 3;
  let stuck = false;
  const log = Array.from({ length: 10 }, (_, i) => ({
    event: { id: `e${i + 1}`, type: "acme.thing", work_id: "w1" },
    sequence: i + 1,
    routed: true,
    scope_id: "s1",
  }));
  const works = Array.from({ length: 10 }, (_, i) => ({
    id: `w${i}`,
    kind: "acme.job",
    scope_id: "s1",
    state: "running",
    correlation_keys: null,
    context: { schema: "acme.v1", data: {} },
    revision: 1,
    created_at: "2026-11-20T10:00:00Z",
    updated_at: `2026-11-20T10:00:00.${String(9 - i).padStart(9, "0")}Z`,
  }));
  const hostHandler: Handler = async (method, params) => {
    const p = decode(StateParams, params);
    assert.equal(p.paged, true);
    const most = Math.min(cut, p.limit ?? cut);
    if (method === "state.works") {
      const from = stuck ? 0 : works.findIndex((w) => w.id === p.cursor?.id);
      const page = works.slice(from + 1, from + 1 + most);
      const last = page[page.length - 1];
      return page.length < most || last === undefined
        ? { works: page }
        : { works: page, next: { at: last.updated_at, id: last.id } };
    }
    const page = log
      .filter((e) => e.sequence > (stuck ? 0 : (p.after ?? 0)))
      .slice(0, most);
    return page.length < most
      ? { events: page }
      : { events: page, next: page[page.length - 1]?.sequence };
  };
  const reads: Record<string, (h: Host) => Promise<string[]>> = {
    events: async (h) => (await h.events()).map((e) => e.event.id ?? ""),
    "events up to a limit": async (h) =>
      (await h.events(1, 5)).map((e) => e.event.id ?? ""),
    "events of a type": async (h) =>
      (await h.events({ type: "acme.thing" })).map((e) => e.event.id ?? ""),
    "a Work's events": async (h) =>
      (await h.workEvents("w1")).map((e) => e.event.id ?? ""),
    works: async (h) =>
      (await h.queryWorks({ order: "-updated" })).map((w) => w.id),
    "works up to a limit": async (h) =>
      (await h.queryWorks({ order: "-updated", limit: 5 })).map((w) => w.id),
  };
  const ext = extension("acme", { version: "1.0.0" }).operation("acme.read", {
    input: t.object({ read: t.string() }),
    handler: async ({ read }, { host }) => ({ ids: await reads[read]!(host) }),
  });
  const { host, end } = await ready(ext, hostHandler);
  const read = (name: string) =>
    host.call("operation.call", {
      operation: "acme.read",
      authority,
      input: { data: { read: name } },
    });
  const all = log.map((e) => e.event.id);
  const every = works.map((w) => w.id);
  for (const [name, ids] of Object.entries({
    events: all,
    "events up to a limit": all.slice(1, 6),
    "events of a type": all,
    "a Work's events": all,
    works: every,
    "works up to a limit": every.slice(0, 5),
  }))
    assert.deepEqual(
      await read(name),
      { output: { schema: "acme.read.v1", data: { ids } } },
      name,
    );
  // A host that answers the same page again is refused, not asked for ever.
  stuck = true;
  for (const name of ["events", "events of a type", "a Work's events", "works"])
    await assert.rejects(read(name), /don't advance|internal/, name);
  end();
});

test("what follows a Work's failure is read with state.retry", async () => {
  const hostHandler: Handler = async (method, params) => {
    if (method !== "state.retry")
      throw new ProtocolError(Code.MethodNotFound, method);
    return decode(StateParams, params).id === "failed"
      ? { execution_id: "x1", failures: 3, blocked: true, exhausted: true }
      : null;
  };
  const ext = extension("acme", { version: "1.0.0" }).operation("acme.retry", {
    input: t.object({}),
    handler: async (_, { host }) => {
      const failed = await host.retry("failed");
      const fine = await host.retry("fine");
      return { exhausted: failed?.exhausted ?? false, fine: fine === null };
    },
  });
  const { host, end } = await ready(ext, hostHandler);
  const out = await host.call("operation.call", {
    operation: "acme.retry",
    authority,
    input: { data: {} },
  });
  assert.deepEqual(out, {
    output: { schema: "acme.retry.v1", data: { exhausted: true, fine: true } },
  });
  end();
});

test("why a Work hasn't started is read with state.start_delay", async () => {
  const hostHandler: Handler = async (method, params) => {
    if (method !== "state.start_delay")
      throw new ProtocolError(Code.MethodNotFound, method);
    const { id } = decode(StateParams, params);
    return id === "queued"
      ? { code: "capacity_scope", queued: true }
      : id === "off"
        ? { code: "scope_inactive" }
        : null;
  };
  const ext = extension("acme", { version: "1.0.0" }).operation("acme.delay", {
    input: t.object({}),
    handler: async (_, { host }) => {
      const queued = await host.startDelay("queued");
      const off = await host.startDelay("off");
      const next = await host.startDelay("next");
      return {
        queued: queued?.queued ?? false,
        off: `${off?.code} ${off?.queued ?? false}`,
        next: next === null,
      };
    },
  });
  const { host, end } = await ready(ext, hostHandler);
  const out = await host.call("operation.call", {
    operation: "acme.delay",
    authority,
    input: { data: {} },
  });
  assert.deepEqual(out, {
    output: {
      schema: "acme.delay.v1",
      data: { queued: true, off: "scope_inactive false", next: true },
    },
  });
  end();
});

test("what holds a Work is read with state.hold", async () => {
  const hostHandler: Handler = async (method, params) => {
    if (method !== "state.hold")
      throw new ProtocolError(Code.MethodNotFound, method);
    return decode(StateParams, params).id === "limited"
      ? {
          kind: "usage_limit",
          reason: "at its usage limit",
          at: "2026-12-25T03:00:00Z",
          until: "2026-12-25T05:48:00Z",
          resets_at: "2026-12-25T05:46:00Z",
        }
      : null;
  };
  const ext = extension("acme", { version: "1.0.0" }).operation("acme.hold", {
    input: t.object({}),
    handler: async (_, { host }) => {
      const limited = await host.hold("limited");
      const free = await host.hold("free");
      return { resets: limited?.resets_at ?? "", free: free === null };
    },
  });
  const { host, end } = await ready(ext, hostHandler);
  const out = await host.call("operation.call", {
    operation: "acme.hold",
    authority,
    input: { data: {} },
  });
  assert.deepEqual(out, {
    output: {
      schema: "acme.hold.v1",
      data: { resets: "2026-12-25T05:46:00Z", free: true },
    },
  });
  end();
});

test("a Work's unread input is read with state.pending", async () => {
  const asked: StateParams[] = [];
  const hostHandler: Handler = async (method, params) => {
    if (method !== "state.pending")
      throw new ProtocolError(Code.MethodNotFound, method);
    const p = decode(StateParams, params);
    asked.push(p);
    return p.id === "busy"
      ? [{ event_id: "e7", sequence: 7, type: "acme.comment", binding: "b" }]
      : null;
  };
  const ext = extension("acme", { version: "1.0.0" }).operation("acme.unread", {
    input: t.object({}),
    handler: async (_, { host }) => {
      const busy = await host.pending("busy");
      const idle = await host.pending("idle");
      return { busy: busy.map((p) => p.type), idle: idle.length };
    },
  });
  const { host, end } = await ready(ext, hostHandler);
  const out = await host.call("operation.call", {
    operation: "acme.unread",
    authority,
    input: { data: {} },
  });
  assert.deepEqual(out, {
    output: {
      schema: "acme.unread.v1",
      data: { busy: ["acme.comment"], idle: 0 },
    },
  });
  assert.deepEqual(asked, [{ id: "busy" }, { id: "idle" }]);
  end();
});

test("configure migrates the KV layout, then hands each entry type its decoded entries", async () => {
  const seen: string[] = [];
  const ext = extension("weather", { version: "0.1.0", kvVersion: 2 })
    .onMigrate((from, to) => void seen.push(`migrate ${from}->${to}`))
    .entryType("weather", {
      config: t.object({ city: t.string() }),
      configure: (entries) =>
        void seen.push(
          ...entries.map((e) => `configure ${e.scopeId} ${e.config.city}`),
        ),
    });
  const { host, end } = await ready(ext);
  const out = await host.call("configure", {
    generation: "g1",
    entries: [
      { scope_id: "s1", type: "weather", config: { city: "london" } },
      { scope_id: "s1", type: "other" },
    ],
    kv: { stored: 0, declared: 2 },
  });
  assert.deepEqual(out, { kv_version: 2 });
  assert.deepEqual(seen, ["migrate 0->2", "configure s1 london"]);
  end();
});

test("an entry's config is validated against its schema, then by its validate hook", async () => {
  const ext = extension("weather", { version: "0.1.0" }).entryType("weather", {
    config: t.object({ city: t.string() }),
    validate: ({ city }) => {
      if (city === "") throw new Error("empty city");
    },
  });
  const { host, end } = await ready(ext);
  assert.deepEqual(
    await host.call("validate", {
      kind: "extension",
      type: "weather",
      config: { city: "london" },
    }),
    {},
  );
  for (const config of [{}, { city: 1 }, { city: "" }]) {
    await assert.rejects(
      host.call("validate", { kind: "extension", type: "weather", config }),
      (e: unknown) => e instanceof ProtocolError && e.code === Code.Invalid,
      JSON.stringify(config),
    );
  }
  end();
});

test("an entry's refusal names each field and why, as config diagnostics", async () => {
  const ext = extension("weather", { version: "0.1.0" }).entryType("weather", {
    config: t.object({
      city: t.string(),
      days: t.optional(t.array(t.integer())),
    }),
    validate: ({ city }) => {
      if (city === "atlantis")
        throw new ConfigError(
          pointer("city"),
          "unknown_city",
          "city must be a place the forecast covers",
        );
    },
  });
  const { host, end } = await ready(ext);
  for (const [config, want] of [
    [
      { city: "x", days: [1, "2"] },
      [{ path: "/days/1", code: "invalid_type" }],
    ],
    [{ city: "x", town: "y" }, [{ path: "/town", code: "unknown_field" }]],
    [{}, [{ path: "/city", code: "missing_field" }]],
    [{ city: "atlantis" }, [{ path: "/city", code: "unknown_city" }]],
  ] as const) {
    await assert.rejects(
      host.call("validate", { kind: "extension", type: "weather", config }),
      (e: unknown) =>
        e instanceof ProtocolError &&
        e.code === Code.Invalid &&
        e.diagnostics.length === want.length &&
        e.diagnostics.every(
          (d, i) =>
            d.path === want[i]!.path &&
            d.code === want[i]!.code &&
            !d.message.includes("atlantis"),
        ),
      JSON.stringify(config),
    );
  }
  end();
});

test("an entry's config is checked again on configure", async () => {
  const ext = extension("weather", { version: "0.1.0" }).entryType("weather", {
    config: t.object({ city: t.string() }),
  });
  const { host, end } = await ready(ext);
  await assert.rejects(
    host.call("configure", {
      generation: "g1",
      entries: [{ scope_id: "s1", type: "weather", config: { town: "x" } }],
      kv: { stored: 0, declared: 0 },
    }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Invalid,
  );
  end();
});

test("malformed params are refused as invalid", async () => {
  const { host, end } = await ready(weather());
  await assert.rejects(
    host.call("operation.call", { operation: 7 }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Invalid,
  );
  end();
});

test("a failing check answers ok false with its message as detail", async () => {
  const ext = extension("weather", { version: "0.1.0" }).check(
    "weather",
    () => {
      throw new Error("service unreachable");
    },
  );
  const { host, end } = await ready(ext);
  assert.deepEqual(
    await host.call("check.run", { check: "weather", config: {} }),
    { ok: false, detail: "service unreachable" },
  );
  end();
});

test("a check may answer a whole result, with data for a program", async () => {
  const answer = {
    ok: true,
    status: "info",
    code: "half_full",
    items: ["tank: 50%"],
    data: { schema: "weather.tank.v1", data: { percent: 50 } },
  };
  const ext = extension("weather", { version: "0.1.0" }).check(
    "weather",
    () => answer,
  );
  const { host, end } = await ready(ext);
  assert.deepEqual(
    await host.call("check.run", { check: "weather", config: {} }),
    answer,
  );
  end();
});

test("the host cancelling a call aborts the handler's signal", async () => {
  let aborted!: () => void;
  const wasAborted = new Promise<void>((r) => (aborted = r));
  const ext = extension("slow", { version: "1.0.0" }).operation("slow.wait", {
    input: t.object({}),
    handler: (_in, { signal }) =>
      new Promise((_resolve, reject) =>
        signal.addEventListener("abort", () => {
          aborted();
          reject(new CancelledError());
        }),
      ),
  });
  const { host, end } = await ready(ext);
  const abort = new AbortController();
  const call = host.call(
    "operation.call",
    { operation: "slow.wait", authority, input: {} },
    abort.signal,
  );
  abort.abort();
  await assert.rejects(call, CancelledError);
  await wasAborted;
  end();
});
