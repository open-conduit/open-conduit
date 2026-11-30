// The yard's three providers over the SDK's test host: the workspace
// lease, sandbox and tunnel checks, the setup failure, the sweep and the
// unsaved report, and the fence's helper run as a fenced launch would run
// it. The loose mode, the negative control, fails each check its defect
// breaks.

import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { mkdtemp, readdir, rm, stat, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { after, test } from "node:test";
import { promisify } from "node:util";
import { Code, ProtocolError } from "@open-conduit/sdk";
import {
  checkResourceProvider,
  checkSandboxProvider,
  checkTunnelProvider,
  testHost,
} from "@open-conduit/sdk/testing";
import { certification } from "./fixtures.ts";
import { build } from "./yard.ts";

const run = promisify(execFile);
const main = resolve(import.meta.dirname, "main.ts");
const helper = [process.execPath, "--conditions=development", main];

const dirs: string[] = [];
after(() =>
  Promise.all(dirs.map((d) => rm(d, { recursive: true, force: true }))),
);

async function host(o: { loose?: boolean } = {}) {
  const stateDir = await mkdtemp(join(tmpdir(), "yard-"));
  dirs.push(stateDir);
  const h = await testHost(build({ helper, ...o }), { stateDir });
  after(() => h.close());
  return h;
}

const owner = { scope_id: "s1", work_id: "w1", execution_id: "e1" };

test("each workspace mode keeps the lease contract", async () => {
  const h = await host();
  for (const mode of ["fresh", "work", "shared"])
    await checkResourceProvider({
      provider: h.resourceProvider("yard"),
      config: {},
      mode,
    });
});

test("a workspace is a directory a sandbox may write, removed once its owner is done", async () => {
  const h = await host();
  const p = h.resourceProvider("yard");
  const { resource } = await p.acquire(owner, { mode: "work" });
  assert.equal(
    resource.dir,
    join(h.stateDir, "resources", "yard", "ws", resource.ref),
  );
  assert.deepEqual(resource.sandbox, { write: [resource.dir] });
  assert.ok((await stat(resource.dir!)).isDirectory());
  // Another execution of the same Work gets the same workspace.
  const again = await p.acquire(
    { ...owner, execution_id: "e2" },
    { mode: "work" },
  );
  assert.equal(again.resource.ref, resource.ref);
  await writeFile(join(resource.dir!, "notes"), "draft");
  assert.deepEqual(await p.unsaved(), [
    {
      ref: resource.ref,
      mode: "work",
      path: resource.dir,
      kept: "uncommitted",
    },
  ]);
  const report = await p.reconcile(() => ({
    known: true,
    executionDone: true,
    workDone: true,
  }));
  assert.equal(report.released, 1);
  await assert.rejects(stat(resource.dir!), { code: "ENOENT" });
  await assert.rejects(
    p.lookup(owner, resource.ref),
    (err) => err instanceof ProtocolError && err.code === Code.ResourceNotFound,
  );
});

test("a setup that fails answers the workspace for inspection, with its output", async () => {
  const h = await host();
  const p = h.resourceProvider("yard");
  const failed = await p.acquire(
    owner,
    { setup: ["/bin/sh", "-c", "echo $GREETING; exit 3"] },
    {
      hostEnv: { GREETING: "hello" },
    },
  );
  assert.equal(failed.setupFailed, true);
  assert.equal(failed.log, "hello\n");
  assert.ok((await stat(failed.resource.dir!)).isDirectory());
  const ok = await p.acquire(
    { ...owner, execution_id: "e2" },
    { setup: ["/bin/sh", "-c", "touch ready"] },
  );
  assert.equal(ok.setupFailed, false);
  assert.deepEqual(await readdir(ok.resource.dir!), ["ready"]);
  // Acquiring again runs it no more.
  assert.equal(
    (await p.acquire({ ...owner, execution_id: "e2" }, { setup: ["false"] }))
      .setupFailed,
    false,
  );
});

test("a sweep removes what no known owner holds, keeping what has work in it", async () => {
  const h = await host();
  const p = h.resourceProvider("yard");
  const empty = await p.acquire(owner, {});
  const busy = await p.acquire({ ...owner, execution_id: "e2" }, {});
  await writeFile(join(busy.resource.dir!, "out"), "x");
  const swept = await p.sweep(() => ({}));
  assert.deepEqual(swept.removed, [
    { ref: empty.resource.ref, mode: "fresh", spare: "owner_unknown" },
  ]);
  assert.deepEqual(swept.kept, [
    {
      ref: busy.resource.ref,
      mode: "fresh",
      spare: "owner_unknown",
      kept: "uncommitted",
    },
  ]);
});

test("the workspace check answers as the certification fixture says", async () => {
  const h = await host();
  const p = h.resourceProvider("yard");
  for (const c of certification.fixture.resources) {
    assert.equal(await p.modeDefault(c.config), c.mode_default ?? "");
    const refused = await p.sandboxWorkspace(c.config, c.mode).then(
      () => false,
      () => true,
    );
    assert.equal(refused, c.sandbox_refused === true, JSON.stringify(c));
  }
});

const fence = {
  policy: {
    config: { write: ["/tmp/out"] },
    paths: { workspace: "/ws/1", run: "/run/1" },
  },
  needs: { write: ["/ws/1/build", "/run/1"] },
  launch: { argv: ["make"], dir: "/ws/1" },
  denied: { write: ["/etc"] },
};

test("the fence keeps the sandbox contract, and adopts only a plan it made whose run is there", async () => {
  const h = await host();
  const p = h.sandboxProvider("yard-fence");
  await checkSandboxProvider({ provider: p, ...fence });
  await assert.rejects(
    p.plan(owner, fence.policy, { hosts: ["api.example"] }, fence.launch),
    (err) => err instanceof ProtocolError && err.code === Code.SandboxDenied,
  );
  const plan = await p.plan(owner, fence.policy, fence.needs, fence.launch);
  await p.adopt(plan, process.pid, 0);
  await assert.rejects(p.adopt(plan, 2 ** 22 + 1, 0), /the fenced run is gone/);
  await assert.rejects(
    p.adopt({ ...plan, argv: ["sh"] }, process.pid, 0),
    /not a plan this fence made/,
  );
  // The seal covers the policy too, and the fence keeps nothing per plan:
  // its key is all it holds.
  const data = plan.data!.data as Record<string, unknown>;
  await assert.rejects(
    p.adopt(
      { ...plan, data: { ...plan.data, data: { ...data, network: true } } },
      process.pid,
      0,
    ),
    /not a plan this fence made/,
  );
  for (let i = 0; i < 3; i++)
    await p.plan(owner, fence.policy, fence.needs, fence.launch);
  assert.deepEqual(
    (await readdir(h.stateDir)).filter((n) => n !== "resources"),
    ["fence.key"],
  );
});

test("a fresh workspace is its execution's alone", async () => {
  const h = await host();
  const p = h.resourceProvider("yard");
  const { resource } = await p.acquire(owner, {});
  await assert.rejects(
    p.lookup({ ...owner, execution_id: "e2" }, resource.ref),
    (err) => err instanceof ProtocolError && err.code === Code.ResourceNotFound,
  );
  assert.equal((await p.lookup(owner, resource.ref)).ref, resource.ref);
});

test("a fenced launch runs with only the environment its policy names", async () => {
  const h = await host();
  const plan = await h
    .sandboxProvider("yard-fence")
    .plan(
      owner,
      { config: { env: ["KEPT"] } },
      {},
      { argv: ["/usr/bin/env"], dir: "/" },
    );
  const [cmd, ...args] = plan.argv!;
  const { stdout } = await run(cmd!, args, {
    env: { PATH: process.env.PATH, KEPT: "yes", DROPPED: "secret" },
  });
  const vars = stdout
    .trim()
    .split("\n")
    .map((l) => l.split("=")[0])
    .sort();
  assert.deepEqual(vars, ["KEPT", "PATH"]);
  const exit = await run(cmd!, [
    ...args.slice(0, -1),
    "/bin/sh",
    "-c",
    "exit 4",
  ]).then(
    () => 0,
    (err: { code: number }) => err.code,
  );
  assert.equal(exit, 4);
});

test("the gate keeps the tunnel contract, relaying to the listener", async () => {
  const h = await host();
  await checkTunnelProvider({
    provider: h.tunnelProvider("yard-gate"),
    config: {},
    refused: { bind: "0.0.0.0:8080" },
    reachable: true,
  });
});

test("the gate publishes the proxy's URL when the config names one", async () => {
  const h = await host();
  const r = h
    .tunnelProvider("yard-gate")
    .start("127.0.0.1:1", { public_url: "https://hooks.example/oc" });
  assert.equal(await r.next(), "https://hooks.example/oc");
  await r.stop();
});

test("the loose mode fails the sandbox and tunnel checks and the fixture's workspace answers", async () => {
  const h = await host({ loose: true });
  await assert.rejects(
    checkSandboxProvider({
      provider: h.sandboxProvider("yard-fence"),
      ...fence,
    }),
    /need outside the policy: answered/,
  );
  await assert.rejects(
    checkTunnelProvider({
      provider: h.tunnelProvider("yard-gate"),
      config: {},
      refused: { bind: "0.0.0.0:8080" },
    }),
    /validate of the refused config: answered/,
  );
  await h.resourceProvider("yard").sandboxWorkspace({ mode: "shared" });
});
