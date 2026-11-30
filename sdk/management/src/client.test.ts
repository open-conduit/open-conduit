import assert from "node:assert/strict";
import { createServer } from "node:http";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import {
  createManagementClient,
  defaultSocketPath,
  ManagementError,
  readTokenFile,
  unwrap,
} from "./index.ts";

function recording(answer: (r: Request) => Response) {
  const seen: Request[] = [];
  return {
    seen,
    fetch: async (r: Request) => {
      seen.push(r.clone());
      return answer(r);
    },
  };
}

const json = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json" },
  });

test("every call carries the credential and the subject", async () => {
  const f = recording(() =>
    json(200, { data: { items: [], next_cursor: "" } }),
  );
  const client = createManagementClient({
    token: "otok_x",
    subject: "acme-ui:alice",
    baseUrl: "https://daemon.example",
    fetch: f.fetch,
  });
  const page = await unwrap(
    client.GET("/v1/runs", { params: { query: { state: "running" } } }),
  );
  assert.deepEqual(page.items, []);
  const r = f.seen[0]!;
  assert.equal(r.url, "https://daemon.example/v1/runs?state=running");
  assert.equal(r.headers.get("authorization"), "Bearer otok_x");
  assert.equal(r.headers.get("open-conduit-subject"), "acme-ui:alice");
});

// IDs often hold "/": each is one percent-encoded path segment.
test("an ID is one path segment", async () => {
  const f = recording(() =>
    json(404, {
      error: {
        code: "not_found",
        message: "no such Work",
        request_id: "req_1",
      },
    }),
  );
  const client = createManagementClient({
    token: "t",
    baseUrl: "http://x",
    fetch: f.fetch,
  });
  await assert.rejects(
    unwrap(
      client.GET("/v1/work/{id}", { params: { path: { id: "manual/3f2a" } } }),
    ),
    (e: unknown) =>
      e instanceof ManagementError &&
      e.status === 404 &&
      e.code === "not_found" &&
      e.requestId === "req_1",
  );
  assert.equal(new URL(f.seen[0]!.url).pathname, "/v1/work/manual%2F3f2a");
});

test("a mutation sends its body and Idempotency-Key", async () => {
  const f = recording(() =>
    json(202, { data: { event_id: "e1", work_id: "w/1" } }),
  );
  const client = createManagementClient({
    token: "t",
    baseUrl: "http://x",
    fetch: f.fetch,
  });
  const out = await unwrap(
    client.POST("/v1/work/{id}/cancel", {
      params: { path: { id: "w/1" }, header: { "Idempotency-Key": "k1" } },
      body: { expected_revision: "3", reason: "moot" },
    }),
  );
  assert.equal(out.event_id, "e1");
  const r = f.seen[0]!;
  assert.equal(r.method, "POST");
  assert.equal(r.headers.get("idempotency-key"), "k1");
  assert.deepEqual(await r.json(), { expected_revision: "3", reason: "moot" });
});

test("the default transport is the management socket", async () => {
  const dir = await mkdtemp(join(tmpdir(), "oc-mgmt-"));
  const socket = join(dir, "management.sock");
  let seen: { url?: string; auth?: string; body: string } = { body: "" };
  const server = createServer((req, res) => {
    let body = "";
    req.on("data", (c: Buffer) => (body += c.toString()));
    req.on("end", () => {
      seen = { url: req.url, auth: req.headers.authorization, body };
      res.writeHead(201, {
        "content-type": "application/json",
        "x-request-id": "req_2",
      });
      res.end(
        JSON.stringify({ data: { work: { id: "manual/1" }, event_id: "e1" } }),
      );
    });
  });
  await new Promise<void>((resolve) => server.listen(socket, resolve));
  try {
    const client = createManagementClient({ token: "t", socketPath: socket });
    const { data, response } = await client.POST("/v1/work", {
      params: { header: { "Idempotency-Key": "k" } },
      body: { scope_id: "ops", kind: "k", binding: "b" },
    });
    assert.equal(response.status, 201);
    assert.equal(response.headers.get("x-request-id"), "req_2");
    assert.equal(data?.data.event_id, "e1");
    assert.equal(seen.url, "/v1/work");
    assert.equal(seen.auth, "Bearer t");
    assert.deepEqual(JSON.parse(seen.body), {
      scope_id: "ops",
      kind: "k",
      binding: "b",
    });
  } finally {
    server.close();
    await rm(dir, { recursive: true, force: true });
  }
});

test("the socket and credential are where the daemon keeps them", async () => {
  assert.equal(
    defaultSocketPath({ OPEN_CONDUIT_SOCKET: "/run/oc.sock" }),
    "/run/oc.sock",
  );
  assert.equal(
    defaultSocketPath({ XDG_STATE_HOME: "/state" }),
    "/state/open-conduit/management.sock",
  );
  const dir = await mkdtemp(join(tmpdir(), "oc-token-"));
  try {
    const file = join(dir, "operator.token");
    await writeFile(
      file,
      JSON.stringify({ token_id: "otok_1", token: "secret" }),
    );
    assert.equal(await readTokenFile(file), "secret");
    await writeFile(file, "{}");
    await assert.rejects(readTokenFile(file));
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
});
