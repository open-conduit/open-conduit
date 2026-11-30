// The farm under the SDK's test host: the container, placement and
// forward checks the Go suite holds it to against a real host
// (integration TestTSFarm), its cleartext mode failing the forward check,
// and a run on a machine calling its toolbelt through the relay.

import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import {
  mkdir,
  mkdtemp,
  readFile,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { createServer } from "node:tls";
import { fileURLToPath } from "node:url";
import { after, test } from "node:test";
import { ForwardPortFile, type ContainerCreated } from "@open-conduit/sdk";
import {
  ForwardAuthority,
  type TestHost,
  checkContainerForwarder,
  checkContainerPlacer,
  checkContainerProvider,
  testHost,
} from "@open-conduit/sdk/testing";
import { Type, build } from "./farm.ts";
import { call } from "./run.ts";

const main = join(dirname(fileURLToPath(import.meta.url)), "main.ts");
const helper = [process.execPath, "--conditions=development", main];
const image = `registry.example/agent@sha256:${"0".repeat(64)}`;

const cleanup: (() => Promise<void> | void)[] = [];
after(async () => {
  for (const c of cleanup) await c();
});

async function farm(o: { cleartext?: boolean } = {}) {
  const dir = await realpath(await mkdtemp(join(tmpdir(), "farm-")));
  const h: TestHost = await testHost(build({ helper, ...o }), {
    containerDirs: { [Type]: dir },
    containerHost: "host-a",
  });
  cleanup.push(
    () => h.close(),
    () => rm(dir, { recursive: true, force: true }),
  );
  return { dir, h, p: h.containerProvider(Type) };
}

const config = (provider: Record<string, unknown> = {}) => ({
  image,
  write: ["{workspace}"],
  provider: { machines: ["m1", "m2"], ...provider },
});

/** Runs a created container's argv as the executor's wrapper does. */
function start(c: ContainerCreated, env: string[] = []): Promise<number> {
  return new Promise((resolve, reject) => {
    const p = spawn(c.argv![0]!, c.argv!.slice(1), {
      env: {
        ...process.env,
        ...Object.fromEntries(
          [...(c.env ?? []), ...env].map((e) => e.split(/=(.*)/s, 2)),
        ),
      },
      stdio: ["ignore", "pipe", "inherit"],
    });
    p.on("error", reject);
    p.on("exit", (code) => resolve(code ?? -1));
  });
}

test("the farm keeps the container contract", async () => {
  const { p, dir } = await farm();
  await checkContainerProvider({
    provider: p,
    host: "host-a",
    policy: {
      config: config(),
      paths: { workspace: dir, run: join(dir, "run") },
    },
    needs: { write: [join(dir, "out")] },
    launch: { argv: ["/bin/sh", "-c", "exit 3"], dir },
    code: 3,
    start: (c) => start(c),
  });
});

test("the farm keeps the placement contract", async () => {
  const { p, dir } = await farm();
  await checkContainerPlacer({
    provider: p,
    policy: { config: config(), paths: { workspace: dir } },
    needs: {},
    launch: { argv: ["/bin/true"], dir },
    dir: "/tmp",
    // The machine's own filesystem: the command's directory, under it.
    pwd: join(dir, "machines", "m1", "site", "tmp"),
  });
});

test("the farm's forward is mutual TLS, and its cleartext mode fails the check", async () => {
  const { p } = await farm();
  const fixture = {
    provider: p,
    config: config({ forward: "10.0.0.5" }),
    // 10.0.0.5 isn't this machine: the host listens on loopback, and the
    // call dials there.
    listenAt: () => "127.0.0.1",
    call: (portFile: string) => call(portFile, "127.0.0.1"),
  };
  await checkContainerForwarder(fixture);
  await assert.rejects(
    checkContainerForwarder({
      ...fixture,
      call: (portFile: string) => call(portFile, "127.0.0.1", true),
    }),
    /called a forward served in cleartext/,
  );
});

test("a plan refuses a write the binding doesn't grant", async () => {
  const { p, dir } = await farm();
  await assert.rejects(
    p.plan(
      { scope_id: "s", work_id: "w", execution_id: "e" },
      { config: config(), paths: { workspace: join(dir, "ws") } },
      { write: ["/etc"] },
      { argv: ["/bin/true"] },
    ),
    (err: { code?: string }) => err.code === "sandbox_denied",
  );
});

test("a run on a machine calls its toolbelt through the relay, over the host's mutual TLS", async () => {
  const { p, dir } = await farm();
  // The host's side: its toolbelt forward for the execution, beside the
  // run's toolbelt socket, as ServeTCP serves it.
  const toolbelt = join(dir, "host", "toolbelt.sock");
  const ca = new ForwardAuthority();
  const creds = ca.credentials("e", "127.0.0.1");
  await mkdir(dirname(toolbelt), { recursive: true });
  for (const [name, content] of Object.entries(creds.files))
    await writeFile(join(dirname(toolbelt), name), content);
  const server = createServer(
    {
      key: creds.server.key,
      cert: creds.server.cert,
      ca: [ca.certificate],
      requestCert: true,
      rejectUnauthorized: true,
      minVersion: "TLSv1.3",
    },
    (s) => {
      s.on("data", () =>
        s.end(
          "HTTP/1.1 200 OK\r\nContent-Length: 7\r\nConnection: close\r\n\r\ntoolbox",
        ),
      );
    },
  );
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  cleanup.push(
    () => new Promise<void>((resolve) => server.close(() => resolve())),
  );
  await writeFile(
    join(dirname(toolbelt), ForwardPortFile),
    `${(server.address() as AddressInfo).port}\n`,
  );

  const owner = { scope_id: "s", work_id: "w", execution_id: "e" };
  const out = join(dir, "ws", "answer");
  const script = `
    const c = require("node:net").connect(process.env.OS_ENDPOINT);
    let body = "";
    c.on("data", (d) => (body += d));
    c.on("end", () => require("node:fs").writeFileSync(${JSON.stringify(out)}, body.slice(body.indexOf("\\r\\n\\r\\n") + 4)));
    c.write("GET / HTTP/1.1\\r\\nHost: toolbelt\\r\\n\\r\\n");`;
  await mkdir(join(dir, "ws"), { recursive: true });
  const plan = await p.plan(
    owner,
    {
      config: config({ forward: "127.0.0.1" }),
      paths: { workspace: join(dir, "ws"), toolbelt },
    },
    { write: [out] },
    {
      argv: [process.execPath, "-e", script],
      dir: join(dir, "ws"),
      env: [`PATH=${process.env.PATH}`],
    },
  );
  const created = await p.create(plan, {
    "dev.open-conduit.host": "host-a",
    "dev.open-conduit.execution": "e",
  });
  assert.equal(await start(created), 0);
  assert.equal(await readFile(out, "utf8"), "toolbox");
});
