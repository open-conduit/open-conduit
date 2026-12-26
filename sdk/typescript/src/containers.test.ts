// Container providers: validate (kind container) and container_provider.*
// as protocol/sdk serves sdk.Extension.Containers, over the test host. A
// reference provider whose machines are held in memory passes the
// container, placement and forward checks, which mirror
// conformance.CheckContainerProvider, CheckContainerPlacer and
// CheckContainerForwarder (the example package, farm, passes the Go suite
// against a real host: integration TestTSFarm). The negative controls are
// providers that break one part each: a forward served in cleartext to a
// private address, a client that doesn't verify the host, a public
// address, a container inspected without its labels and a removal that isn't
// gone.

import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { connect } from "node:net";
import { dirname, join } from "node:path";
import type { Duplex } from "node:stream";
import { after, test } from "node:test";
import { connect as tlsConnect } from "node:tls";
import { Code, ConfigError, NoCapacityError, ProtocolError } from "./errors.ts";
import {
  ContainerLabel,
  type ContainerSpec,
  type ContainerStatus,
  type ForwardMaterial,
  extension,
} from "./extension.ts";
import {
  ForwardPortFile,
  dialForward,
  forwardAddress,
  forwardClientOptions,
  forwardFiles,
} from "./forward.ts";
import { t } from "./schema.ts";
import {
  checkContainerForwardDelivery,
  checkContainerForwarder,
  checkContainerPlacer,
  checkContainerProvider,
  containerDigest,
  type TestContainerProvider,
  type TestHost,
  testHost,
} from "./testing.ts";
import type { ContainerSize } from "./wire.ts";

const type = "mem";
const image = `registry.example/run@sha256:${"a".repeat(64)}`;

interface Box {
  id: string;
  machine: string;
  labels: Record<string, string>;
  image: string;
  code: number;
  startedAt?: Date;
  exited: boolean;
}

const settings = t.object({
  machines: t.array(t.string()),
  forward: t.optional(t.string()),
});

type Breaks = {
  /** Inspects a container without the labels it was created with. */
  dropsLabels?: boolean;
  /** A removed container still inspects as there. */
  keepsRemoved?: boolean;
  /** Carries the forward's material to a box at its launch only. */
  deliversOnce?: boolean;
  /** Never says a destroyed machine is gone for good. */
  goneIsUnavailable?: boolean;
};

/**
 * The reference provider: machines named by the settings, each a map of
 * boxes. A box's run "exits" with the code its launch's env names when the
 * test starts it, as an executor's wrapper would run it.
 */
function reference(breaks: Breaks = {}, size?: ContainerSize) {
  const boxes = new Map<string, Box>();
  const delivered: Record<string, string>[] = [];
  const destroyed = new Set<string>();
  /** What each box's machine holds of the forward: only what was delivered. */
  const machines = new Map<string, ForwardMaterial>();
  let n = 0;
  const machineOf = (id: string) => id.split("/")[0] ?? "";
  const state = (b: Box): ContainerStatus => ({
    ref: breaks.dropsLabels ? { id: b.id } : { id: b.id, labels: b.labels },
    daemon: `mem:${b.machine}`,
    image: b.image,
    running: b.startedAt !== undefined && !b.exited,
    exit_code: b.code,
    ...(b.startedAt ? { started_at: b.startedAt } : {}),
  });
  const spec: ContainerSpec<typeof settings> = {
    settings,
    validate: (c) => {
      if (c.provider.machines.length === 0)
        throw new ConfigError("/provider/machines", "empty", "name a machine");
    },
    plan: ({ config, needs, launch, placement }) => {
      for (const w of needs.write ?? [])
        if (!(config.write ?? []).some((g) => w === g || w.startsWith(`${g}/`)))
          throw new ProtocolError(
            Code.SandboxDenied,
            `write ${w} is outside the binding's grant`,
          );
      const machine = placement || config.provider.machines[0]!;
      const code = Number(
        (launch.env ?? []).find((e) => e.startsWith("EXIT="))?.slice(5) ?? 0,
      );
      return {
        image: config.image,
        summary: `on ${machine}`,
        data: { schema: "mem.plan.v1", data: { machine, code } },
      };
    },
    create: ({ plan, labels }) => {
      const { machine, code } = plan.data.data as {
        machine: string;
        code: number;
      };
      const id = `${machine}/${++n}`;
      boxes.set(id, {
        id,
        machine,
        labels,
        image: plan.image,
        code,
        exited: false,
      });
      return {
        ref: { id, labels },
        daemon: `mem:${machine}`,
        argv: ["mem-wrapper", id],
        ...(size ? { size } : {}),
      };
    },
    signal: () => {},
    stop: (ref) => {
      const b = boxes.get(ref.id);
      if (b) b.exited = true;
    },
    inspect: (ref) => {
      const b = boxes.get(ref.id);
      return b
        ? state(b)
        : {
            ref: { id: ref.id },
            daemon: `mem:${machineOf(ref.id)}`,
            gone: true,
          };
    },
    list: (owner) =>
      [...boxes.values()]
        .filter(
          (b) =>
            owner.execution_id === "" ||
            b.labels[ContainerLabel.Execution] === owner.execution_id,
        )
        .map(state),
    remove: (ref) => {
      if (!breaks.keepsRemoved) boxes.delete(ref.id);
    },
    forward: (c) => c.provider.forward ?? "",
    place: ({ config, prefer }) => {
      const id = config.provider.machines.includes(prefer)
        ? prefer
        : config.provider.machines[0]!;
      return { id, daemon: `mem:${id}` };
    },
    siteRun: async (placement, c) => {
      if (destroyed.has(placement))
        throw new ProtocolError(
          breaks.goneIsUnavailable ? Code.SiteUnavailable : Code.SiteGone,
          "the machine was destroyed",
        );
      if (!["m1", "m2"].includes(placement))
        throw new ProtocolError(Code.SiteUnavailable, "no such machine");
      return new Promise((resolve, reject) => {
        const p = spawn(c.argv[0]!, c.argv.slice(1), {
          cwd: c.dir || "/",
          env: Object.fromEntries(c.env.map((e) => e.split(/=(.*)/s, 2))),
        });
        const out: Buffer[] = [];
        p.stdout.on("data", (d: Buffer) => out.push(d));
        p.on("error", reject);
        p.on("close", (code) =>
          resolve({ exitCode: code ?? -1, stdout: Buffer.concat(out) }),
        );
        p.stdin.end(c.stdin);
      });
    },
    collect: () => {},
    deliverForward: (ref, m) => {
      delivered.push({ id: ref.id, ...m });
      if (!breaks.deliversOnce || !machines.has(ref.id))
        machines.set(ref.id, m);
    },
    reattach: (ref, at) => ({
      ref,
      daemon: at.pin.daemon,
      argv: ["mem-wrapper", ref.id, at.tokenFile],
      replays: true,
    }),
  };
  const ext = extension("mem", { version: "0.1.0" }).containerProvider(
    type,
    spec,
  );
  /** Runs a box as its wrapper would: started now, exited with its code. */
  const start = async (c: { ref: { id: string } }) => {
    const b = boxes.get(c.ref.id)!;
    b.startedAt = new Date(Date.now() + 1);
    b.exited = true;
    return b.code;
  };
  return { ext, start, boxes, delivered, destroyed, machines };
}

const hosts: TestHost[] = [];
after(() => hosts.forEach((h) => h.close()));

async function served(breaks: Breaks = {}, size?: ContainerSize) {
  const r = reference(breaks, size);
  const h = await testHost(r.ext, {
    containerDirs: { [type]: "/sdktest/state/containers/mem" },
    containerHost: "host-a",
    containerFormerHosts: ["host-old"],
  });
  hosts.push(h);
  return { ...r, h, p: h.containerProvider(type) };
}

const config = (o: Record<string, unknown> = {}) => ({
  image,
  write: ["/work"],
  provider: { machines: ["m1", "m2"], ...o },
});

const fixture = (
  p: TestContainerProvider,
  start: (c: { ref: { id: string } }) => Promise<number>,
) => ({
  provider: p,
  host: "host-a",
  policy: { config: config() },
  needs: { write: ["/work/out"] },
  launch: { argv: ["/bin/true"], env: ["EXIT=3"] },
  code: 3,
  start,
});

test("the manifest declares each container type with what its spec gives", async () => {
  const { ext } = reference();
  assert.deepEqual(ext.manifest.provides.containers, [
    {
      type,
      forward: true,
      place: true,
      collect: true,
      reattach: true,
      deliver_forward: true,
    },
  ]);
  const plain = extension("x", { version: "0.1.0" }).containerProvider("p", {
    plan: () => ({ image, data: {} }),
    create: () => ({ ref: { id: "c" }, argv: ["run"] }),
    signal: () => {},
    stop: () => {},
    inspect: (ref) => ({ ref, gone: true }),
    list: () => [],
    remove: () => {},
    probe: true,
  });
  assert.deepEqual(plain.manifest.provides.containers, [
    { type: "p", probe: true },
  ]);
  assert.throws(
    () =>
      extension("y", { version: "0.1.0" }).containerProvider("p", {
        plan: () => ({ image, data: {} }),
        create: () => ({ ref: { id: "c" }, argv: ["run"] }),
        signal: () => {},
        stop: () => {},
        inspect: (ref) => ({ ref, gone: true }),
        list: () => [],
        remove: () => {},
        place: () => ({ id: "m", daemon: "d" }),
      }),
    /both place and siteRun/,
  );
  assert.throws(
    () =>
      extension("z", { version: "0.1.0" }).containerProvider("p", {
        plan: () => ({ image, data: {} }),
        create: () => ({ ref: { id: "c" }, argv: ["run"] }),
        signal: () => {},
        stop: () => {},
        inspect: (ref) => ({ ref, gone: true }),
        list: () => [],
        remove: () => {},
        deliverForward: () => {},
      }),
    /delivers a forward but has no forward/,
  );
});

test("the reference provider keeps the container contract", async () => {
  const { p, start } = await served();
  await checkContainerProvider(fixture(p, start));
});

test("the reference provider keeps the placement contract", async () => {
  const check = async (breaks: Breaks) => {
    const { p, destroyed } = await served(breaks);
    await checkContainerPlacer({
      provider: p,
      policy: { config: config() },
      needs: {},
      launch: { argv: ["/bin/true"] },
      dir: "/",
      destroy: (placement) => {
        destroyed.add(placement);
      },
    });
  };
  await check({});
  await assert.rejects(check({ goneIsUnavailable: true }), /want site_gone/);
});

/** One GET through a connected socket, with a bearer token when given, resolving the response's body. */
function get(socket: Duplex, token?: string): Promise<string> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    socket.on("data", (d: Buffer) => chunks.push(d));
    socket.on("error", reject);
    socket.on("end", () => {
      const text = Buffer.concat(chunks).toString();
      const at = text.indexOf("\r\n\r\n");
      if (!text.startsWith("HTTP/1.1 200") || at < 0)
        reject(new Error(`no response: ${JSON.stringify(text)}`));
      else resolve(text.slice(at + 4));
    });
    socket.write(
      `GET / HTTP/1.1\r\nHost: toolbelt\r\n${token === undefined ? "" : `Authorization: Bearer ${token}\r\n`}Connection: close\r\n\r\n`,
    );
  });
}

const port = async (portFile: string) =>
  Number((await readFile(portFile, "utf8")).trim());

/** The run's client as a gateway is: dialForward. */
const verified = async (portFile: string) =>
  get(await dialForward(portFile, "127.0.0.1"));

const cleartext = async (portFile: string) =>
  get(
    await new Promise<Duplex>(async (resolve, reject) => {
      const s = connect(await port(portFile), "127.0.0.1", () => resolve(s));
      s.once("error", reject);
    }),
  );

const onLoopback = () => "127.0.0.1";

test("the reference provider's forward is mutual TLS under the host's CA", async () => {
  const { p } = await served();
  await checkContainerForwarder({
    provider: p,
    config: config({ forward: "10.0.0.5" }),
    listenAt: onLoopback,
    call: verified,
  });
  // On loopback itself, as on a host whose containers share its network.
  await checkContainerForwarder({
    provider: p,
    config: config({ forward: "127.0.0.1" }),
    call: verified,
  });
});

/** A run's call from what its machine was delivered: the files written where its client reads them, the host they name dialled, its token presented. */
const fromMachine =
  (machines: Map<string, ForwardMaterial>) =>
  async (ref: { id: string }): Promise<string> => {
    const m = machines.get(ref.id);
    if (m === undefined) throw new Error("nothing was delivered to the run");
    const dir = await mkdtemp(join(tmpdir(), "machine-"));
    try {
      for (const [name, content] of Object.entries(forwardFiles(m)))
        await writeFile(join(dir, name), content, { mode: 0o600 });
      return await get(
        await dialForward(join(dir, ForwardPortFile), ""),
        m.token,
      );
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  };

/** Starts a box on m1 for the delivery check. */
const runOn = (p: TestContainerProvider) => async () => {
  const owner = { scope_id: "s", work_id: "w", execution_id: "e" };
  const plan = await p.plan(owner, { config: config() }, {}, { argv: ["x"] });
  plan.digest = containerDigest(plan.image, plan.data);
  return (await p.create(plan, { [ContainerLabel.Execution]: "e" })).ref;
};

test("the reference provider delivers the forward's material to its runs each time the host serves it", async () => {
  const { p, machines } = await served();
  await checkContainerForwardDelivery({
    provider: p,
    config: config({ forward: "127.0.0.1" }),
    run: runOn(p),
    call: fromMachine(machines),
  });
});

// The negative control: a provider that carries the material to its run
// only at the launch leaves it calling a forward that's gone after a
// restart.
test("a provider that delivers the forward's material only at the launch fails the delivery check", async () => {
  const { p, machines } = await served({ deliversOnce: true });
  await assert.rejects(
    checkContainerForwardDelivery({
      provider: p,
      config: config({ forward: "127.0.0.1" }),
      run: runOn(p),
      call: fromMachine(machines),
    }),
    /served the forward again/,
  );
});

test("a forward served in cleartext to a private address fails the forward check", async () => {
  const { p } = await served();
  const broken: [string, (portFile: string) => Promise<string>, RegExp][] = [
    // Negative control: a client that falls back to cleartext calls a
    // forward served in cleartext.
    [
      "falls back to cleartext",
      async (portFile) => verified(portFile).catch(() => cleartext(portFile)),
      /called a forward served in cleartext/,
    ],
    // A client that never speaks TLS can't reach the host's forward.
    ["cleartext only", cleartext, /could not call the forward/],
    // A client that presents its certificate but doesn't verify the host's.
    [
      "doesn't verify the host",
      async (portFile) => {
        const o = await forwardClientOptions(dirname(portFile));
        const n = await port(portFile);
        return get(
          await new Promise<Duplex>((resolve, reject) => {
            const s = tlsConnect(
              { ...o, host: "127.0.0.1", port: n, rejectUnauthorized: false },
              () => resolve(s),
            );
            s.once("error", reject);
          }),
        );
      },
      /the host's CA didn't sign/,
    ],
  ];
  for (const [name, call, why] of broken)
    await assert.rejects(
      checkContainerForwarder({
        provider: p,
        config: config({ forward: "10.0.0.5" }),
        listenAt: onLoopback,
        call,
      }),
      why,
      `${name}: the check passed`,
    );
  for (const addr of ["8.8.8.8", "forward.example", "0.0.0.0"])
    await assert.rejects(
      checkContainerForwarder({
        provider: p,
        config: config({ forward: addr }),
        listenAt: onLoopback,
        call: verified,
      }),
      /not a loopback or private IP/,
      addr,
    );
});

test("a provider that drops a container's labels or keeps removed ones fails the container check", async () => {
  for (const [breaks, why] of [
    [{ dropsLabels: true }, /label dev\.open-conduit\.host is undefined/],
    [{ keepsRemoved: true }, /a removed container must be gone/],
  ] as const) {
    const { p, start } = await served(breaks);
    await assert.rejects(
      checkContainerProvider(fixture(p, start)),
      why,
      JSON.stringify(breaks),
    );
  }
});

test("forwardAddress allows only a literal loopback or private IP", () => {
  for (const ok of [
    "127.0.0.1",
    "10.1.2.3",
    "172.16.0.1",
    "192.168.1.1",
    "::1",
    "fd00::1",
    "::ffff:10.0.0.1",
  ])
    assert.doesNotThrow(() => forwardAddress(ok), ok);
  for (const bad of [
    "8.8.8.8",
    "172.32.0.1",
    "0.0.0.0",
    "::",
    "2001:db8::1",
    "fd00::1%eth0",
    "::1%lo0",
    "localhost",
    "",
  ])
    assert.throws(() => forwardAddress(bad), Error, bad);
});

test("validate checks the provider settings at /provider and the spec's own rules", async () => {
  const { h } = await served();
  await h.validate("container", type, config());
  await assert.rejects(
    h.validate("container", type, { image, provider: { machines: "m1" } }),
    (err: ProtocolError) =>
      err.code === Code.Invalid &&
      err.diagnostics.some((d) => d.path === "/provider/machines"),
  );
  await assert.rejects(
    h.validate("container", type, { image, provider: { machines: [] } }),
    (err: ProtocolError) =>
      err.diagnostics.length === 1 &&
      err.diagnostics[0]!.path === "/provider/machines" &&
      err.diagnostics[0]!.code === "empty",
  );
});

test("a refusal crosses with its code and words, and anything else as internal", async () => {
  const { p, h } = await served();
  const owner = { scope_id: "s", work_id: "w", execution_id: "e" };
  await assert.rejects(
    p.plan(owner, { config: config() }, { write: ["/etc"] }, { argv: ["x"] }),
    (err: ProtocolError) =>
      err.code === Code.SandboxDenied &&
      err.detail === "write /etc is outside the binding's grant",
  );
  // Settings that no longer match the schema run nothing.
  await assert.rejects(
    p.plan(owner, { config: { image, provider: {} } }, {}, { argv: ["x"] }),
    (err: ProtocolError) => err.code === Code.SandboxUnavailable,
  );
  await assert.rejects(
    p.siteRun("m9", { argv: ["/bin/true"] }),
    (err: ProtocolError) => err.code === Code.SiteUnavailable,
  );
  let refusal: ProtocolError = new NoCapacityError("every machine is busy", {
    resetAt: "2030-01-01T00:00:00Z",
    inUse: true,
    reasonCode: "runner_minutes",
    endsAt: "2030-02-01T00:00:00Z",
  });
  const failing = extension("f", { version: "0.1.0" }).containerProvider("f", {
    plan: () => {
      throw new Error("the daemon's secret error text");
    },
    create: () => {
      throw refusal;
    },
    signal: () => {},
    stop: () => {},
    inspect: (ref) => ({ ref, gone: true }),
    list: () => [],
    remove: () => {},
  });
  const fh = await testHost(failing);
  hosts.push(fh);
  const fp = fh.containerProvider("f");
  await assert.rejects(
    fp.plan(owner, { config: config() }, {}, { argv: ["x"] }),
    (err: ProtocolError) =>
      err.code === Code.Internal && !err.message.includes("secret"),
  );
  await assert.rejects(
    fp.create({ image, data: {} }, {}),
    (err: NoCapacityError) =>
      err instanceof NoCapacityError &&
      err.code === Code.NoCapacity &&
      err.detail === "every machine is busy" &&
      err.resetAt === "2030-01-01T00:00:00Z" &&
      err.inUse &&
      err.reasonCode === "runner_minutes" &&
      err.endsAt === "2030-02-01T00:00:00Z",
  );
  // One that says nothing more than its reason never reads as if it did.
  refusal = new ProtocolError(Code.NoCapacity, "the quota is used up");
  await assert.rejects(
    fp.create({ image, data: {} }, {}),
    (err: NoCapacityError) =>
      err instanceof NoCapacityError &&
      err.resetAt === undefined &&
      !err.inUse &&
      err.reasonCode === undefined &&
      err.endsAt === undefined,
  );
  // A capability the type doesn't declare isn't served.
  await assert.rejects(
    fp.forward(config()),
    (err: ProtocolError) => err.code === Code.MethodNotFound,
  );
  await assert.rejects(
    h.call("container_provider.inspect", { type: "other", ref: { id: "x" } }),
    (err: ProtocolError) => err.code === Code.MethodNotFound,
  );
});

test("a call's context carries the host's container directory, labels and the type's bindings", async () => {
  let seen: unknown;
  const ext = extension("c", { version: "0.1.0" }).containerProvider("c", {
    plan: () => ({ image, data: {} }),
    create: () => ({ ref: { id: "c" }, argv: ["run"] }),
    signal: () => {},
    stop: () => {},
    inspect: (ref) => ({ ref, gone: true }),
    list: (_owner, ctx) => {
      seen = {
        dir: ctx.dir,
        host: ctx.hostLabel,
        former: ctx.formerHosts,
        uses: ctx.uses,
      };
      return [];
    },
    remove: () => {},
  });
  const h = await testHost(ext, {
    containerDirs: { c: "/state/containers/c" },
    containerHost: "host-a",
    containerFormerHosts: ["host-old"],
  });
  hosts.push(h);
  const uses = [
    { scope_id: "s", binding: "b", provider: "c", config: { image } },
    { scope_id: "s", binding: "d", provider: "other", config: { image } },
  ];
  await h.configure([], { containers: uses });
  await h
    .containerProvider("c")
    .list({ scope_id: "", work_id: "", execution_id: "" });
  assert.deepEqual(seen, {
    dir: "/state/containers/c",
    host: "host-a",
    former: ["host-old"],
    uses: [uses[0]],
  });
});

test("collect, reattach and deliverForward are served for a type that declares them", async () => {
  const { p, start, delivered } = await served();
  const owner = { scope_id: "s", work_id: "w", execution_id: "e" };
  const plan = await p.plan(
    owner,
    { config: config() },
    {},
    { argv: ["x"], env: ["EXIT=0"] },
  );
  plan.digest = containerDigest(plan.image, plan.data);
  const c = await p.create(plan, { [ContainerLabel.Execution]: "e" });
  await start(c);
  await p.collect(c.ref);
  const again = await p.reattach(c.ref, {
    pin: {
      digest: plan.digest,
      image: plan.image,
      daemon: c.daemon!,
      id: c.ref.id,
      run: "/run",
      at: new Date().toISOString(),
    },
    paths: { run: "/run" },
    tokenFile: "/run/token",
    sameHost: false,
  });
  assert.deepEqual(again.argv, ["mem-wrapper", c.ref.id, "/run/token"]);
  assert.equal(again.replays, true);
  const material = {
    host: "10.0.0.5",
    port: "4711",
    ca: "ca",
    client: "client",
    token: "token",
  };
  await p.deliverForward(c.ref, material);
  assert.deepEqual(delivered, [{ id: c.ref.id, ...material }]);
  assert.equal(again.daemon, c.daemon);
  // Inspecting the started box reports its start as RFC 3339.
  const st = await p.inspect(c.ref);
  assert.ok(st.started_at && !Number.isNaN(Date.parse(st.started_at)));
});

test("the size a provider reports it provisioned reaches the host with the container", async () => {
  const gib = 2 ** 30;
  const owner = { scope_id: "s", work_id: "w", execution_id: "e" };
  const create = async (size?: ContainerSize) => {
    const { p } = await served({}, size);
    const plan = await p.plan(
      owner,
      { config: { ...config(), limits: { cpus: 3, memory: "12g" } } },
      {},
      { argv: ["x"] },
    );
    plan.digest = containerDigest(plan.image, plan.data);
    return p.create(plan, { [ContainerLabel.Execution]: "e" });
  };
  // The provider rounded the binding's 3 CPUs and 12g up to its 4 x 16 GiB
  // machine, and says so.
  const reported = await create({ cpus: 4, memory_bytes: 16 * gib });
  assert.deepEqual(reported.size, { cpus: 4, memory_bytes: 16 * gib });
  // One that can't tell reports none, and the host falls back to the
  // binding's limits.
  const silent = await create();
  assert.equal(silent.size, undefined);
});
