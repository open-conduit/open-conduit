import assert from "node:assert/strict";
import { test } from "node:test";
import {
  createManagementClient,
  ManagementError,
  readTokenFile,
  unwrap,
} from "./index.ts";

// Against a running daemon: the Go integration test TestManagementClientTS
// starts one with a scope `ops` whose binding `agent` shows its output
// while it runs, then runs this with its socket and credential (`make
// ts-client-check`). Without them it is skipped.
const socketPath = process.env.OPEN_CONDUIT_TEST_SOCKET;
const tokenFile = process.env.OPEN_CONDUIT_TEST_TOKEN_FILE;
const liveText = process.env.OPEN_CONDUIT_TEST_LIVE_TEXT ?? "";

test(
  "create Work, list its runs and read the running one's live output",
  { skip: socketPath === undefined && "run with make ts-client-check" },
  async () => {
    const client = createManagementClient({
      socketPath,
      token: await readTokenFile(tokenFile),
    });
    const health = await unwrap(client.GET("/v1/health"));
    assert.equal(health.state, "ready");

    const created = await unwrap(
      client.POST("/v1/work", {
        params: { header: { "Idempotency-Key": "ts-client-create-1" } },
        body: {
          scope_id: "ops",
          kind: "fixture.conversation",
          binding: "agent",
          context: { schema: "fixture.task.v1", data: { task: "say hello" } },
        },
      }),
    );
    const id = created.work.id;
    assert.equal(created.work.scope_id, "ops");
    const work = await unwrap(
      client.GET("/v1/work/{id}", { params: { path: { id } } }),
    );
    assert.equal(work.id, id);

    // The daemon starts it; its run is listed once it has.
    let run: { id: string; state: string } | undefined;
    for (let i = 0; i < 200 && run?.state !== "running"; i++) {
      const page = await unwrap(
        client.GET("/v1/runs", { params: { query: { work_id: id } } }),
      );
      run = page.items[0];
      if (run?.state !== "running") {
        await new Promise((resolve) => setTimeout(resolve, 25));
      }
    }
    assert.equal(run?.state, "running", "the Work's run never started");

    const live = await unwrap(
      client.GET("/v1/runs/{id}/live", {
        params: { path: { id: run!.id }, query: { tail: "4096" } },
      }),
    );
    assert.equal(live.run_id, run!.id);
    assert.ok(
      live.outputs.some((o) => o.content.includes(liveText)),
      `no output holds ${JSON.stringify(liveText)}: ${JSON.stringify(live.outputs)}`,
    );

    await assert.rejects(
      unwrap(
        client.GET("/v1/work/{id}", {
          params: { path: { id: "manual/none" } },
        }),
      ),
      (e: unknown) => e instanceof ManagementError && e.code === "not_found",
    );
  },
);
