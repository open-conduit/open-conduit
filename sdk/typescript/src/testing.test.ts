// The test host serving a source-owning extension: what it accepts, writes
// and refuses, as the daemon would. No process, network or real clock.

import assert from "node:assert/strict";
import { createHmac } from "node:crypto";
import { test } from "node:test";
import { Code, OperationError, ProtocolError } from "./errors.ts";
import { extension, type Extension, type SourceAddress } from "./extension.ts";
import { type EventsQuery, text } from "./host.ts";
import { t } from "./schema.ts";
import { TestClock, testHost, testStart } from "./testing.ts";
import type { ChoiceListResult } from "./wire.ts";

const sign = (secret: string, body: string) =>
  createHmac("sha256", secret).update(body).digest("hex");

/** A helpdesk: each ticket is one Work, and an agent can wait for one to resolve. */
function desk(): Extension {
  return extension("desk", { version: "0.1.0" })
    .ingressType("desk", {
      config: t.object({ secret: t.string() }),
      families: [
        { type: "desk.ticket.opened", re_derivable: true },
        { type: "desk.ticket.resolved", re_derivable: true },
      ],
      sources: (entries) =>
        entries.map((e) => ({
          name: `desk/${e.scopeId}`,
          namespace: "desk",
          scopeId: e.scopeId,
          intervalSeconds: 60,
          data: { secret: e.config.secret },
        })),
      push: (source, d) => {
        const ticket = JSON.parse(text(d.body)) as {
          id: string;
          status: string;
          schema?: string;
        };
        return {
          observations: [
            {
              id: ticket.id,
              version: ticket.status,
              event: {
                type: `desk.ticket.${ticket.status}`,
                delivery_id: `${ticket.id}@${ticket.status}`,
                ...(ticket.schema
                  ? { data: { schema: ticket.schema, data: { id: ticket.id } } }
                  : {}),
                correlation_key: {
                  source: source.namespace,
                  external_id: ticket.id,
                },
              },
            },
          ],
        };
      },
      reconcile: (_source, scan) =>
        scan.cursor
          ? { scan_id: scan.scan_id ?? "", complete: true }
          : { scan_id: "s-1", next_cursor: "2", complete: false },
      webhook: async (source, req, ctx) => {
        if (
          req.headers.get("x-sig") !== sign(source.data!.secret, text(req.body))
        )
          return { status: 401 };
        const { added } = await ctx.deliver({
          id: req.headers.get("x-id") ?? "",
          body: req.body,
        });
        return { status: added.every(Boolean) ? 202 : 200 };
      },
    })
    .route("desk", {
      match: ({ event }) => ({
        match: event.event.type === "desk.ticket.opened",
        create_id: `desk/${event.event.correlation_key?.external_id}`,
        kind: "desk.ticket",
      }),
      samples: ({ now }) => [
        {
          id: "opened",
          title: "A ticket opens",
          event: { type: "desk.ticket.opened", occurred_at: now },
        },
      ],
    })
    .workKind("desk.ticket", { trigger: (inputs) => inputs.length - 1 })
    .wait("desk.wait_resolved", {
      input: t.object({ ticket: t.string() }),
      handler: ({ ticket }) => ({
        wait: {
          keys: [{ source: "desk", external_id: ticket }],
          types: ["desk.ticket.resolved"],
        },
        output: { ticket },
      }),
    })
    .emit("desk.note", {
      input: t.object({ ticket: t.string(), note: t.string() }),
      commit: true,
      handler: ({ ticket, note }) => ({
        event: { type: "desk.ticket.noted", delivery_id: `${ticket}/${note}` },
        commit: () => ({
          records: [{ namespace: "desk", key: `note/${ticket}`, value: note }],
          output: { noted: ticket },
        }),
      }),
    })
    .family({ type: "desk.ticket.noted", re_derivable: false, loss: "notes" })
    .schema("desk.ticket", 1, 2)
    .emit("desk.say", {
      input: t.object({ schema: t.string() }),
      handler: ({ schema }) => ({
        event: {
          type: "desk.ticket.noted",
          delivery_id: schema,
          data: { schema, data: { said: true } },
        },
      }),
    })
    .operation("desk.derive", {
      input: t.object({ parent: t.string(), schema: t.string() }),
      handler: async ({ parent, schema }, { host }) => {
        const r = await host.accept({
          scopeId: "s1",
          parent,
          event: {
            type: "desk.ticket.noted",
            source: "desk",
            delivery_id: `derived/${schema}`,
            data: { schema, data: {} },
          },
        });
        return { added: r.added };
      },
    })
    .operation("desk.query", {
      input: t.object({ query: t.record(t.any()) }),
      handler: async ({ query }, { host }) => ({
        ids: (
          await host.call(
            "state.works",
            query,
            t.array(t.object({ id: t.string() }, { open: true })),
          )
        ).map((w) => w.id),
      }),
    })
    .operation("desk.token", {
      input: t.object({}),
      handler: async (_in, { host, authority }) => {
        const v = await host.secrets(authority.scope_id, ["token"]);
        return { token: v.token ?? "" };
      },
    })
    .operation("desk.live", {
      input: t.object({}),
      handler: async (_in, { host }) => ({
        ids: (await host.queryWorks({ states: ["running"] })).map((w) => w.id),
      }),
    })
    .operation("desk.claim", {
      input: t.object({ ticket: t.string() }),
      handler: async ({ ticket }, { host }) => {
        // Absent-only: a second claim conflicts.
        await host.commit({
          checks: [{ namespace: "desk", key: `claim/${ticket}`, absent: true }],
          puts: [{ namespace: "desk", key: `claim/${ticket}`, value: "mine" }],
        });
        return {};
      },
    });
}

async function configured(o: Parameters<typeof testHost>[1] = {}) {
  const host = await testHost(desk(), o);
  await host.configure([
    { scope_id: "s1", type: "desk", config: { secret: "hush" } },
  ]);
  return host;
}

test("configure registers the extension's sources and webhook paths", async (t) => {
  const host = await configured();
  t.after(() => host.close());
  assert.deepEqual(
    host.sources().map((s) => s.name),
    ["desk/s1"],
  );
});

test("a signed webhook is delivered through push and accepted once; a retry adds nothing", async (t) => {
  const host = await configured();
  t.after(() => host.close());
  const body = JSON.stringify({ id: "T-1", status: "opened" });
  const req = { headers: { "X-Sig": sign("hush", body), "X-Id": "d1" }, body };
  assert.equal((await host.webhook("/desk/s1", req)).status, 202);
  assert.equal((await host.webhook("/desk/s1", req)).status, 200);
  const events = host.events();
  assert.equal(events.length, 1);
  assert.equal(events[0]?.event.type, "desk.ticket.opened");
  assert.equal(events[0]?.event.source, "desk");
  assert.equal(events[0]?.event.received_at, testStart);
  // A forged one is refused before anything is accepted, and an unregistered path never reaches the extension.
  assert.equal(
    (await host.webhook("/desk/s1", { ...req, headers: { "X-Sig": "no" } }))
      .status,
    401,
  );
  assert.equal((await host.webhook("/desk/s9", req)).status, 404);
  assert.equal(host.events().length, 1);
});

/** A mailbox whose URL ends in a token, beside one whose sender signs. */
function mailbox(
  addresses: (source: string) => SourceAddress[],
  path = (source: string) => `/${source}/tok`,
): Extension {
  return extension("mail", { version: "0.1.0" }).ingressType("mail", {
    config: t.object({}),
    families: [{ type: "mail.received", re_derivable: true }],
    sources: (entries) =>
      entries.map((e) => ({
        name: `mail/${e.scopeId}`,
        namespace: "mail",
        scopeId: e.scopeId,
        intervalSeconds: 60,
        webhook: e.scopeId !== "polled",
      })),
    webhook: () => ({ status: 202 }),
    addresses: (source) => addresses(source.name),
    reveal: async (source, name, { host }) => {
      if (name !== "in") throw new ProtocolError(Code.NotFound, "no such box");
      const { hook } = await host.secrets(source.scopeId, ["hook"]);
      if (!hook) throw new OperationError("secret_unavailable", "no secret");
      return path(source.name);
    },
  });
}

const mailEntries = ["s1", "polled"].map((scope_id) => ({
  scope_id,
  type: "mail",
  config: {},
}));

test("a source says where to send, and a secret address is shown only when asked for", async (t) => {
  const ext = mailbox(() => [
    { name: "in", secret: true, senders: [] },
    { name: "signed", senders: [{ id: "list-1", since: testStart }] },
    { name: "team", path: "/mail/s1/team?x=1" },
  ]);
  assert.equal(ext.manifest.provides.addresses, true);
  const host = await testHost(ext, { secrets: { s1: { hook: "hush" } } });
  t.after(() => host.close());
  await host.configure(mailEntries);
  // The source that takes no webhook has no address.
  assert.deepEqual(await host.addresses(), [
    { source: "mail/s1", name: "in", secret: true, senders: [] },
    {
      source: "mail/s1",
      name: "signed",
      path: "/mail/s1",
      senders: [{ id: "list-1", since: testStart }],
    },
    { source: "mail/s1", name: "team", path: "/mail/s1/team?x=1" },
  ]);
  assert.equal(await host.revealAddress("mail/s1", "in"), "/mail/s1/tok");
  for (const [source, name] of [
    ["mail/s1", "other"],
    ["mail/polled", "in"],
    ["mail/gone", "in"],
  ] as const)
    await assert.rejects(host.revealAddress(source, name), ProtocolError);
});

test("an address the host would drop fails the test host, and a secret one never carries its path", async (t) => {
  const listing = async (a: SourceAddress[]) => {
    const host = await testHost(mailbox(() => a));
    t.after(() => host.close());
    await host.configure(mailEntries);
    return host.addresses();
  };
  assert.deepEqual(await listing([{ secret: true, path: "/mail/s1/tok" }]), [
    { source: "mail/s1", secret: true },
  ]);
  await assert.rejects(listing([{ path: "/mail/other" }]));
  await assert.rejects(listing([{}, {}]));

  const host = await testHost(
    mailbox(
      () => [{ name: "in", secret: true }],
      () => "/elsewhere/tok",
    ),
    { secrets: { s1: { hook: "hush" } } },
  );
  t.after(() => host.close());
  await host.configure(mailEntries);
  await assert.rejects(
    host.revealAddress("mail/s1", "in"),
    (e: unknown) => e instanceof Error && !e.message.includes("tok"),
  );
});

test("addresses needs a webhook", () => {
  assert.throws(
    () =>
      extension("mail", { version: "0.1.0" }).ingressType("mail", {
        config: t.object({}),
        families: [{ type: "mail.received", re_derivable: true }],
        sources: () => [],
        addresses: () => [],
      }),
    /addresses needs webhook/,
  );
});

test("an entry's field says what it can name, and a service that refuses is an error", async (run) => {
  let listed: ChoiceListResult = {
    choices: [
      { value: "R1", name: "Atrium" },
      { value: "R2", private: true },
    ],
    truncated: true,
  };
  const ext = extension("rooms", { version: "0.1.0" })
    .entryType("rooms", {
      config: t.object({ site: t.string() }),
      choices: {
        room: async (entry, { host }) => {
          const { key } = await host.secrets(entry.scopeId, ["key"]);
          if (key !== "good")
            throw new OperationError("rooms_refused", "the service refused");
          assert.equal(entry.config.site, "hq");
          return listed;
        },
      },
    })
    .entryType("rooms-plain", { config: t.object({}) });
  assert.deepEqual(ext.manifest.provides.extensions, [
    { type: "rooms", choices: ["room"] },
    { type: "rooms-plain" },
  ]);
  const host = await testHost(ext, {
    secrets: { s1: { key: "good" }, s2: { key: "bad" } },
  });
  run.after(() => host.close());
  await host.configure(
    ["s1", "s2"].map((scope_id) => ({
      scope_id,
      type: "rooms",
      name: "main",
      config: { site: "hq" },
    })),
  );
  const entry = { scopeId: "s1", type: "rooms", name: "main" };
  assert.deepEqual(await host.choices(entry, "room"), listed);
  await assert.rejects(
    host.choices({ ...entry, scopeId: "s2" }, "room"),
    (e: unknown) => e instanceof OperationError && e.code === "rooms_refused",
  );
  await assert.rejects(
    host.choices({ ...entry, name: "other" }, "room"),
    ProtocolError,
  );
  // The host never asks about a field that isn't declared, and refuses a list
  // with a choice that has no value.
  await assert.rejects(host.choices(entry, "site"));
  listed = { choices: [{ value: "" }] };
  await assert.rejects(host.choices(entry, "room"));
});

test("reconcileAll reads a source to its last page", async (t) => {
  const host = await configured();
  t.after(() => host.close());
  const pages = await host.reconcileAll("desk/s1");
  assert.deepEqual(
    pages.map((p) => [p.next_cursor, p.complete]),
    [
      ["2", false],
      [undefined, true],
    ],
  );
});

test("the clock moves only when the test moves it", async (t) => {
  const clock = new TestClock();
  const host = await configured({ clock });
  t.after(() => host.close());
  clock.advance(90_000);
  const samples = await host.samples(
    "desk",
    {
      id: "s1",
      name: "s1",
      config: {},
      revision: 1,
      created_at: testStart,
      updated_at: testStart,
    },
    { name: "r", handler: "desk", binding: "b", config: {} },
  );
  assert.equal(samples[0]?.event.occurred_at, "2026-10-24T12:01:30.000Z");
  await host.push("desk/s1", {
    id: "d2",
    body: JSON.stringify({ id: "T-2", status: "opened" }),
  });
  assert.equal(host.events()[0]?.event.received_at, "2026-10-24T12:01:30.000Z");
});

test("routes, triggers and wait operations answer through the host", async (t) => {
  const host = await configured();
  t.after(() => host.close());
  const decision = await host.route("desk", {
    event: {
      type: "desk.ticket.opened",
      correlation_key: { source: "desk", external_id: "T-3" },
    },
    scope: {
      id: "s1",
      name: "s1",
      config: {},
      revision: 1,
      created_at: testStart,
      updated_at: testStart,
    },
    route: { name: "r", handler: "desk", binding: "b", config: {} },
  });
  assert.equal(decision.create_id, "desk/T-3");
  assert.equal(
    await host.trigger("desk.ticket", [{ type: "a" }, { type: "b" }]),
    1,
  );
  const waited = await host.operation("desk.wait_resolved", { ticket: "T-3" });
  assert.deepEqual(waited.output, { ticket: "T-3" });
  assert.deepEqual(waited.wait?.wait.types, ["desk.ticket.resolved"]);
});

test("an emission is accepted for the calling execution and its commit writes KV", async (t) => {
  const host = await configured();
  t.after(() => host.close());
  const out = await host.operation("desk.note", {
    ticket: "T-4",
    note: "rang",
  });
  assert.deepEqual(out.output, { noted: "T-4" });
  assert.equal(out.event?.event.source, "execution/sdktest-execution");
  assert.equal(out.event?.event.work_id, "sdktest-work");
  assert.equal(host.kvText("desk", "note/T-4"), "rang");
  // The same emission again is a duplicate: nothing new is accepted or written.
  const again = await host.operation("desk.note", {
    ticket: "T-4",
    note: "rang",
  });
  assert.equal(again.added, false);
  assert.equal(host.events().length, 1);
});

test("secrets come from options, scoped to configured scopes", async (t) => {
  const host = await configured({ secrets: { s1: { token: "t0k" } } });
  t.after(() => host.close());
  assert.deepEqual((await host.operation("desk.token")).output, {
    token: "t0k",
  });
  await assert.rejects(
    host.operation("desk.token", {}, { scope_id: "elsewhere" }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Unauthorized,
  );
});

test("state reads see seeded Work, filtered as the host filters them", async (t) => {
  const work = (id: string, state: string) => ({
    id,
    kind: "desk.ticket",
    scope_id: "s1",
    state,
    correlation_keys: null,
    context: {},
    revision: 1,
    created_at: testStart,
    updated_at: testStart,
  });
  const host = await configured({
    works: [
      work("w1", "running"),
      work("w2", "completed"),
      work("w3", "running"),
    ],
  });
  t.after(() => host.close());
  assert.deepEqual((await host.operation("desk.live")).output, {
    ids: ["w1", "w3"],
  });
});

test("a KV precondition that fails conflicts and writes nothing", async (t) => {
  const host = await configured();
  t.after(() => host.close());
  await host.operation("desk.claim", { ticket: "T-5" });
  assert.equal(host.kvText("desk", "claim/T-5"), "mine");
  await assert.rejects(
    host.operation("desk.claim", { ticket: "T-5" }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Conflict,
  );
});

test("an operation's own refusal reaches the test as it reaches an agent", async (t) => {
  const host = await configured();
  t.after(() => host.close());
  await assert.rejects(
    host.operation("desk.note", { ticket: "T-6" }),
    (e: unknown) => e instanceof OperationError && e.code === "bad_request",
  );
  await assert.rejects(
    host.operation("desk.nope"),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Undeclared,
  );
});

const work = (id: string, o: Record<string, unknown> = {}) => ({
  id,
  kind: "desk.ticket",
  scope_id: "s1",
  state: "running",
  correlation_keys: null,
  context: {},
  revision: 1,
  created_at: testStart,
  updated_at: testStart,
  ...o,
});

test("state.works filters by source and executor, as the host's query does", async (t) => {
  const host = await configured({
    works: [
      work("w1", {
        latest_executor: "claude",
        correlation_keys: [{ source: "desk", external_id: "T-1" }],
      }),
      work("w2", {
        latest_executor: "codex",
        correlation_keys: [{ source: "github", external_id: "1" }],
      }),
      // With no subject key, a Work's source is its kind.
      work("w3", { latest_executor: "claude" }),
    ],
  });
  t.after(() => host.close());
  const ids = async (query: Record<string, unknown>) =>
    (await host.operation("desk.query", { query })).output;
  assert.deepEqual(await ids({ executor: "claude" }), { ids: ["w1", "w3"] });
  assert.deepEqual(await ids({ sources: ["desk"] }), { ids: ["w1"] });
  assert.deepEqual(await ids({ sources: ["desk.ticket", "github"] }), {
    ids: ["w2", "w3"],
  });
  const under = (source: string, external_id: string) =>
    ids({ key_prefix: { source, external_id } });
  assert.deepEqual(await under("desk", "T-"), { ids: ["w1"] });
  assert.deepEqual(await under("github", "T-"), { ids: [] });
});

test("state.works orders by instant, not by how the time is written", async (t) => {
  const host = await configured({
    works: [
      work("a", { created_at: "2026-10-24T12:00:00.500Z" }),
      // Earlier, though it sorts after as a string.
      work("b", { created_at: "2026-10-24T12:00:00Z" }),
    ],
  });
  t.after(() => host.close());
  assert.deepEqual((await host.operation("desk.query", { query: {} })).output, {
    ids: ["b", "a"],
  });
  assert.deepEqual(
    (await host.operation("desk.query", { query: { order: "-created" } }))
      .output,
    {
      ids: ["a", "b"],
    },
  );
});

test("state.works caps a page at MaxWorksPage", async (t) => {
  const works = Array.from({ length: 1001 }, (_, i) =>
    work(`w${String(i).padStart(4, "0")}`),
  );
  const host = await configured({ works });
  t.after(() => host.close());
  const out = (await host.operation("desk.query", { query: { limit: 5000 } }))
    .output as { ids: string[] };
  assert.equal(out.ids.length, 1000);
});

test("a page of events or works is bounded by its size, as the host's is", async (test) => {
  const mib = 1 << 20;
  // The fourth is larger than a page, so it has one to itself.
  const sizes = [...Array(3).fill(mib), 9 * mib, ...Array(9).fill(mib)];
  const text = (i: number) => "x".repeat(sizes[i]);
  const ids = sizes.map((_, i) => `r${String(i).padStart(2, "0")}`);
  const pages = [
    ids.slice(0, 3),
    ids.slice(3, 4),
    ids.slice(4, 11),
    ids.slice(11),
  ];
  const id = (r: { id?: string; event?: unknown }) =>
    r.id ?? (r.event as { delivery_id: string }).delivery_id;
  const host = await testHost(
    extension("reader", { version: "0.1.0" }).operation("reader.read", {
      input: t.object({ method: t.string(), rows: t.string() }),
      handler: async ({ method, rows }, { host }) => {
        const query = method === "state.work_events" ? { id: "r00" } : {};
        const pages: string[][] = [];
        for (let from = {}; ;) {
          const page = await host.call(
            method,
            { ...query, ...from, paged: true },
            t.record(t.any()),
          );
          pages.push((page[rows] as { id?: string }[]).map(id));
          if (page.next === undefined) break;
          from =
            method === "state.works"
              ? { cursor: page.next }
              : { after: page.next };
        }
        // A caller that predates pages is refused, never sent some of them.
        const unpaged = await host.call(method, query, t.any()).then(
          () => "answered",
          (e: unknown) => (e instanceof ProtocolError ? e.code : String(e)),
        );
        const read =
          method === "state.works"
            ? await host.works()
            : method === "state.events"
              ? await host.events()
              : await host.workEvents("r00");
        return { pages, unpaged, read: read.map(id) };
      },
    }),
    {
      scopes: ["s1"],
      events: ids.map((id, i) => ({
        scopeId: "s1",
        event: {
          type: "desk.opened",
          source: "desk",
          delivery_id: id,
          work_id: "r00",
          data: { schema: "desk.v1", data: { text: text(i) } },
        },
      })),
      works: ids.map((id, i) =>
        work(id, { context: { schema: "desk.v1", data: { text: text(i) } } }),
      ),
    },
  );
  test.after(() => host.close());
  for (const [method, rows] of [
    ["state.events", "events"],
    ["state.work_events", "events"],
    ["state.works", "works"],
  ])
    assert.deepEqual(
      (await host.operation("reader.read", { method, rows })).output,
      { pages, unpaged: Code.Invalid, read: ids },
      method,
    );
});

test("a malformed works query is refused, as the host refuses it", async (t) => {
  const host = await configured({ works: [work("w1")] });
  t.after(() => host.close());
  for (const query of [
    { order: "bogus-updated" },
    { limit: -1 },
    { states: ["paused"] },
  ]) {
    await assert.rejects(
      host.operation("desk.query", { query }),
      (e: unknown) => e instanceof ProtocolError && e.code === Code.Invalid,
      JSON.stringify(query),
    );
  }
});

test("an emitted payload must name the current version of a declared schema", async (t) => {
  const host = await configured();
  t.after(() => host.close());
  const out = await host.operation("desk.say", { schema: "desk.ticket.v2" });
  assert.equal(out.event?.event.data?.schema, "desk.ticket.v2");
  for (const schema of [
    "desk.ticket.v1",
    "desk.ticket.v3",
    "desk.other.v1",
    "acme.ticket.v2",
    "desk.ticket",
  ]) {
    await assert.rejects(
      host.operation("desk.say", { schema }),
      (e: unknown) => e instanceof ProtocolError && e.code === Code.Schema,
      schema,
    );
  }
  assert.equal(host.events().length, 1);
});

test("events answers what a query selects, in the configured scopes", async (test) => {
  const event = (id: string, type: string, key: string, source = "desk") => ({
    type,
    source,
    delivery_id: id,
    correlation_key: { source: "desk", external_id: key },
  });
  const host = await testHost(
    extension("reader", { version: "0.1.0" }).operation("reader.read", {
      input: t.object({ query: t.any() }),
      handler: async ({ query }, { host }) =>
        (await host.events(query as EventsQuery)).map(
          (e) => e.event.delivery_id,
        ),
    }),
    {
      scopes: ["s1", "s2"],
      events: [
        { scopeId: "s1", event: event("a", "desk.opened", "T-1") },
        { scopeId: "s1", event: event("b", "desk.resolved", "T-1") },
        { scopeId: "s2", event: event("c", "desk.opened", "T-2", "annex") },
      ],
    },
  );
  test.after(() => host.close());
  for (const [query, want] of [
    [{}, ["a", "b", "c"]],
    [{ type: "desk.opened" }, ["a", "c"]],
    [{ type: "desk.opened", after: 1 }, ["c"]],
    [{ type: "desk.opened", scopes: ["s1"] }, ["a"]],
    [{ type: "desk.opened", source: "annex" }, ["c"]],
    [{ source: "desk" }, ["a", "b"]],
    [{ scopes: ["s3"] }, []],
    [{ correlation: { source: "desk", external_id: "T-1" } }, ["a", "b"]],
  ] as [EventsQuery, string[]][])
    assert.deepEqual(
      (await host.operation("reader.read", { query })).output,
      want,
      JSON.stringify(query),
    );
});

test("event.accept refuses a payload of an undeclared schema", async (t) => {
  const host = await configured({
    events: [
      {
        scopeId: "s1",
        event: { type: "desk.ticket.opened", source: "desk", delivery_id: "p" },
      },
    ],
  });
  t.after(() => host.close());
  const parent = host.events()[0]!.event.id!;
  assert.deepEqual(
    (await host.operation("desk.derive", { parent, schema: "desk.ticket.v2" }))
      .output,
    { added: true },
  );
  await assert.rejects(
    host.operation("desk.derive", { parent, schema: "desk.ticket.v1" }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Schema,
  );
});

test("a delivery whose observations carry an undeclared schema accepts nothing", async (t) => {
  const host = await configured();
  t.after(() => host.close());
  await assert.rejects(
    host.push("desk/s1", {
      id: "d1",
      body: JSON.stringify({
        id: "T-7",
        status: "opened",
        schema: "desk.nope.v1",
      }),
    }),
    (e: unknown) => e instanceof ProtocolError && e.code === Code.Schema,
  );
  assert.equal(host.events().length, 0);
  await host.push("desk/s1", {
    id: "d2",
    body: JSON.stringify({
      id: "T-7",
      status: "opened",
      schema: "desk.ticket.v2",
    }),
  });
  assert.equal(host.events().length, 1);
});

/** Puts a value under the lease of an epoch of attempt x. */
const fence = (held: { execution_id: string; owner: string; epoch: number }) =>
  extension("fence", { version: "0.1.0" }).operation("fence.put", {
    input: t.object({ epoch: t.integer(), value: t.string() }),
    handler: async ({ epoch, value }, { host }) => {
      await host.commit({
        lease: { ...held, epoch },
        puts: [{ namespace: "fence", key: "k", value }],
      });
      return {};
    },
  });

test("a commit under a lease applies only while it is held", async (ctx) => {
  const held = { execution_id: "x", owner: "host", epoch: 2 };
  const host = await testHost(fence(held), { leases: [held] });
  ctx.after(() => host.close());
  await host.operation("fence.put", { epoch: 2, value: "newer" });
  await assert.rejects(
    host.operation("fence.put", { epoch: 1, value: "stale" }),
    (err) => err instanceof ProtocolError && err.code === Code.LeaseLost,
  );
  assert.equal(host.kvText("fence", "k"), "newer");
});

test("a commit under a lease is refused on a host that can't check one", async (ctx) => {
  const held = { execution_id: "x", owner: "host", epoch: 2 };
  const host = await testHost(fence(held), { ignoreLeases: true });
  ctx.after(() => host.close());
  await assert.rejects(
    host.operation("fence.put", { epoch: 2, value: "unfenced" }),
    (err) => err instanceof ProtocolError && err.code === Code.Unsupported,
  );
  assert.equal(host.kvText("fence", "k"), undefined);
});

test("list reads every entry when they outgrow one message", async (ctx) => {
  const kv = Array.from({ length: 80 }, (_, i) => ({
    namespace: "hoard",
    key: `k/${String(i).padStart(2, "0")}`,
    value: "x".repeat(256 << 10),
  }));
  const hoard = extension("hoard", { version: "0.1.0" }).operation(
    "hoard.count",
    {
      input: t.object({}),
      handler: async (_, { host }) => {
        const all = await host.list("hoard", "k/");
        return {
          keys: all.map((e) => e.key),
          bytes: all.reduce((n, e) => n + e.value.length, 0),
        };
      },
    },
  );
  const host = await testHost(hoard, { kv });
  ctx.after(() => host.close());
  assert.deepEqual((await host.operation("hoard.count", {})).output, {
    keys: kv.map((e) => e.key),
    bytes: 80 * (256 << 10),
  });
});

/** A mailbox whose sender signs, which also resolves a secret to use. */
function signedMailbox(): Extension {
  return extension("mail", { version: "0.1.0" }).ingressType("mail", {
    config: t.object({}),
    families: [{ type: "mail.received", re_derivable: true }],
    sources: (entries) =>
      entries.map((e) => ({
        name: `mail/${e.scopeId}`,
        namespace: "mail",
        scopeId: e.scopeId,
        intervalSeconds: 60,
      })),
    webhook: async (source, request, { host }) => {
      if (!request.headers.get("x-signature")) return { status: 401 };
      const own = await host.deliverySecrets(source.scopeId, ["hook"]);
      const app = await host.deliverySecrets(source.scopeId, ["hook"], "app");
      const used = await host.secrets(source.scopeId, ["token"]);
      const ok = own.hook === "hush" && app.hook === "app" && used.token;
      return { status: ok ? 202 : 503 };
    },
  });
}

test("a webhook handler resolves its secret as a check of a delivery", async (t) => {
  const host = await testHost(signedMailbox(), {
    secrets: { s1: { hook: "hush", token: "tok" } },
    connectionSecrets: [
      { scopeId: "s1", connection: "app", values: { hook: "app" } },
    ],
  });
  t.after(() => host.close());
  await host.configure([{ scope_id: "s1", type: "mail", config: {} }]);
  assert.equal((await host.webhook("/mail/s1")).status, 401);
  assert.deepEqual(host.secretResolves(), []);
  const signed = { headers: { "X-Signature": "s" } };
  assert.equal((await host.webhook("/mail/s1", signed)).status, 202);
  assert.deepEqual(host.secretResolves(), [
    { scope_id: "s1", delivery: true, names: ["hook"] },
    { scope_id: "s1", connection: "app", delivery: true, names: ["hook"] },
    { scope_id: "s1", names: ["token"] },
  ]);
});

test("an operation says what it opened in the batch that records it", async (run) => {
  const opens = (source: string) =>
    extension("desk", { version: "0.1.0" }).operation("desk.open", {
      input: t.object({ title: t.string() }),
      handler: async ({ title }, { host, authority }) => {
        await host.commit({
          puts: [{ namespace: "desk", key: "ticket/T-9", value: title }],
          opened: [
            {
              id: "ticket/T-9",
              work_id: authority.work_id,
              execution_id: authority.execution_id,
              keys: [{ source, external_id: "ticket/T-9" }],
              display: { title },
            },
          ],
        });
        return {};
      },
    });
  const host = await testHost(opens("desk/s1"));
  run.after(() => host.close());
  await host.configure([]);
  await host.operation("desk.open", { title: "Broken lamp" });
  assert.deepEqual(
    host.opened().map((o) => [o.id, o.keys?.[0]?.external_id]),
    [["ticket/T-9", "ticket/T-9"]],
  );
  const other = await testHost(opens("another/s1"));
  run.after(() => other.close());
  await other.configure([]);
  await assert.rejects(other.operation("desk.open", { title: "Broken lamp" }));
  assert.deepEqual(other.opened(), []);
});
