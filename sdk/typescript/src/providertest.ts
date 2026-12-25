// The resource, sandbox and tunnel provider checks, for a TypeScript
// provider reached through the test host (TestHost.resourceProvider,
// sandboxProvider, tunnelProvider). Each resolves when the provider keeps
// the contract the host relies on (extension.ResourceProvider,
// SandboxProvider and TunnelProvider, and the resources.workspace,
// sandboxes.policy and tunnels.policy criteria `extension certify` runs)
// and rejects with what it broke, so a package's own tests hold it there
// before certify does.

import { randomBytes } from "node:crypto";
import {
  type IncomingMessage,
  type ServerResponse,
  createServer,
} from "node:http";
import type { AddressInfo } from "node:net";
import { Code, ProtocolError } from "./errors.ts";
import type {
  TestResourceProvider,
  TestSandboxPolicy,
  TestSandboxProvider,
  TestTunnelProvider,
} from "./testing.ts";
import { checkPublicURL } from "./tunnel.ts";
import type { ResourceOwner, SandboxLaunch, SandboxNeeds } from "./wire.ts";

const fail = (message: string): never => {
  throw new Error(message);
};

const show = (v: unknown) => JSON.stringify(v);

const code = (err: unknown) =>
  err instanceof ProtocolError ? err.code : String(err);

async function refused(
  what: string,
  p: Promise<unknown>,
  want?: string,
): Promise<void> {
  const err = await p.then(
    () => undefined,
    (e: unknown) => e ?? new Error("refused"),
  );
  if (err === undefined) fail(`${what}: answered, want a refusal`);
  if (want !== undefined && code(err) !== want)
    fail(`${what}: refused with ${code(err)}, want ${want}`);
}

/** A resource provider to check, with a config and mode it acquires under. */
export interface ResourceFixture {
  provider: TestResourceProvider;
  /** A resource config the provider acquires under. */
  config: unknown;
  /** The mode to acquire in (default: the config's own). Name fresh to check a lease is its execution's alone. */
  mode?: string;
  /**
   * A version by the provider's naming that no longer exists, for a provider
   * whose resources have versions. Leave it out for a mode whose resource
   * Works share: there, another Work gets the one already made.
   */
  goneVersion?: string;
  /**
   * Some files the resource holds at the version it is first made at, by
   * path, for a provider that reads them with none made (read). At least one
   * is in a directory.
   */
  files?: Record<string, string>;
}

/** Checks what a provider reads for a Work that has nothing made (ResourceFixture.files). */
async function checkRead(
  f: ResourceFixture,
  files: Record<string, string>,
  reader: ResourceOwner,
  version: string,
): Promise<void> {
  const read = (names: string[], at = version) =>
    f.provider.read(reader, f.config, { version: at, files: names });
  const names = Object.keys(files).sort();
  const nested = names.find((n) => n.includes("/"));
  if (nested === undefined)
    return fail("the fixture has no file in a directory");
  const dir = nested.slice(0, nested.lastIndexOf("/") + 1);
  const missing = "conformance/not/there";
  const got = await read([...names, missing, dir.slice(0, -1)]).catch((err) =>
    fail(`read of files: ${String(err)}`),
  );
  const sorted = (r: Record<string, string>) =>
    show(Object.entries(r).sort(([a], [b]) => (a < b ? -1 : 1)));
  if (sorted(got) !== sorted(files))
    fail(`read answered ${sorted(got)}, not ${sorted(files)}`);
  const beneath = await read([dir, "conformance/nowhere/"]).catch((err) =>
    fail(`read of a directory's files: ${String(err)}`),
  );
  for (const name of names)
    if (name.startsWith(dir) && beneath[name] !== files[name])
      fail(
        `read of ${show(dir)} has ${show(beneath[name])} for ${show(name)}, not ${show(files[name])}`,
      );
  if (f.goneVersion !== undefined)
    await refused(
      "read of a version that no longer exists",
      read(names, f.goneVersion),
      Code.ResourceVersion,
    );
}

/**
 * Checks the lease contract the host relies on
 * (extension.ResourceProvider): acquiring again for the same owner and
 * mode returns the same lease; lookup returns it to its owner and refuses
 * another Work's lookup (and, for a fresh lease, which is its execution's
 * alone, another execution's of the same Work), and an unknown reference,
 * with resource_not_found, never creating one; reconcile keeps the lease of an
 * owner still running, and runs again, once the owner is done, without
 * failing. A provider that names the version a resource holds (snapshot)
 * names the same one however an unchanged resource is handed out. One that
 * finds out the newest (refresh) says so of the owner's lease alone, says the
 * same when the host only looks, and leaves the version the resource holds as
 * it was. Given a goneVersion, it refuses to make a resource at that with
 * resource_version, leaving nothing, and makes one at the version another
 * Work's holds. Given files, it reads them at that version, by name and by
 * directory, for a Work that has nothing made, leaves out what isn't there,
 * and refuses to read a goneVersion.
 */
export async function checkResourceProvider(f: ResourceFixture): Promise<void> {
  const p = f.provider;
  const owner: ResourceOwner = {
    scope_id: "conformance-scope",
    work_id: "conformance-work",
    execution_id: "conformance-execution",
  };
  const other: ResourceOwner = {
    scope_id: "conformance-scope",
    work_id: "conformance-other-work",
    execution_id: "conformance-other-execution",
  };
  const request = f.mode ? { mode: f.mode } : {};
  const first = await p
    .acquire(owner, f.config, request)
    .catch((err) => fail(`acquire: ${String(err)}`));
  if (first.setupFailed) fail("acquire: the fixture's setup failed");
  if (!first.resource.ref || !first.resource.kind)
    fail(`acquire: a resource needs a kind and a ref: ${show(first.resource)}`);
  const again = await p
    .acquire(owner, f.config, request)
    .catch((err) => fail(`acquire again: ${String(err)}`));
  if (
    again.resource.ref !== first.resource.ref ||
    again.resource.dir !== first.resource.dir
  )
    fail(
      `acquiring again for the same owner and mode made another lease: ${show(again.resource.ref)}, first ${show(first.resource.ref)}`,
    );
  if (again.resource.created)
    fail("acquiring again said the resource was created, which it already was");
  const ref = first.resource.ref;
  const found = await p
    .lookup(owner, ref)
    .catch((err) => fail(`lookup of the owner's lease: ${String(err)}`));
  if (found.ref !== ref || found.dir !== first.resource.dir)
    fail(`lookup answered ${show(found)}, not the acquired lease`);
  for (const [how, r] of [
    ["acquiring again", again.resource],
    ["lookup", found],
  ] as const)
    if (r.snapshot !== first.resource.snapshot)
      fail(
        `${how} named the snapshot ${show(r.snapshot)} of a resource nothing changed, first ${show(first.resource.snapshot)}`,
      );
  await refused(
    "lookup of a lease by another Work",
    p.lookup(other, ref),
    Code.ResourceNotFound,
  );
  if (f.mode === "fresh")
    await refused(
      "lookup of a fresh lease by another execution of its Work",
      p.lookup({ ...owner, execution_id: "conformance-next-execution" }, ref),
      Code.ResourceNotFound,
    );
  // Before the refresh, which may make the newest version known where the
  // look has to find it out.
  let lookRefused: unknown;
  const looked = await p
    .refresh(owner, f.config, { ref, look: true })
    .catch((err: unknown) => {
      lookRefused = err;
      return undefined;
    });
  const newest = await p.refresh(owner, f.config, { ref }).catch((err) => {
    if (code(err) === Code.MethodNotFound) return undefined;
    return fail(`refresh of the owner's lease: ${String(err)}`);
  });
  if (newest !== undefined) {
    if (newest.snapshot !== first.resource.snapshot)
      fail(
        `refresh says the resource holds ${show(newest.snapshot)}, which was made at ${show(first.resource.snapshot)}`,
      );
    if (newest.latest !== newest.snapshot && !newest.next)
      fail("refresh doesn't say how to bring the newer version in");
    if (lookRefused !== undefined)
      fail(`refresh with look: ${String(lookRefused)}`);
    if (newest.latest && looked?.latest !== newest.latest)
      fail(
        `refresh with look says the newest version is ${show(looked?.latest)}, and without it ${show(newest.latest)}`,
      );
    const after = await p.lookup(owner, ref);
    if (after.snapshot !== first.resource.snapshot)
      fail(
        `refresh moved the resource from ${show(first.resource.snapshot)} to ${show(after.snapshot)}`,
      );
    await refused(
      "refresh of a lease by another Work",
      p.refresh(other, f.config, { ref }),
      Code.ResourceNotFound,
    );
  }
  if (f.files !== undefined)
    await checkRead(f, f.files, other, first.resource.snapshot ?? "");
  if (f.goneVersion !== undefined) {
    await refused(
      "acquire at a version that no longer exists",
      p.acquire(other, f.config, { ...request, version: f.goneVersion }),
      Code.ResourceVersion,
    );
    const version = first.resource.snapshot ?? "";
    const made = await p
      .acquire(other, f.config, { ...request, version })
      .catch((err) => fail(`acquire at a version: ${String(err)}`));
    if (!made.resource.created)
      fail("acquire refused a version and left a resource at another");
    if (made.resource.snapshot !== version)
      fail(
        `acquire at version ${show(version)} made ${show(made.resource.snapshot)}`,
      );
  }
  const unknown = `conformance-unknown-${randomBytes(4).toString("hex")}`;
  await refused(
    "lookup of a reference no lease has",
    p.lookup(owner, unknown),
    Code.ResourceNotFound,
  );
  await refused(
    "lookup of a reference no lease has, asked again",
    p.lookup(owner, unknown),
    Code.ResourceNotFound,
  );
  const running = (o: ResourceOwner) =>
    o.execution_id === owner.execution_id ? { known: true } : {};
  await p
    .reconcile(running)
    .catch((err) => fail(`reconcile while the owner runs: ${String(err)}`));
  const kept = await p
    .lookup(owner, ref)
    .catch((err) =>
      fail(`reconcile released a running owner's lease: ${String(err)}`),
    );
  if (kept.ref !== ref)
    fail(
      `after reconcile, lookup answered ${show(kept.ref)}, not ${show(ref)}`,
    );
  const done = () => ({
    known: true,
    executionDone: true,
    executionSucceeded: true,
    workDone: true,
    workSucceeded: true,
  });
  for (const pass of ["once the owner is done", "again"]) {
    const r = await p
      .reconcile(done)
      .catch((err) => fail(`reconcile ${pass}: ${String(err)}`));
    for (const n of [r.active, r.released, r.removed, r.retained])
      if (!Number.isInteger(n) || n < 0)
        fail(`reconcile ${pass}: counts must be whole numbers: ${show(r)}`);
  }
}

/** A sandbox provider to check, with a launch its policy allows and needs it must deny. */
export interface SandboxFixture {
  provider: TestSandboxProvider;
  policy: TestSandboxPolicy;
  needs: SandboxNeeds;
  launch: SandboxLaunch;
  /** Needs outside the policy, which plan must refuse with sandbox_denied. */
  denied: SandboxNeeds;
}

/**
 * Checks the sandbox contract the host relies on
 * (extension.SandboxProvider, sandboxes.policy): a launch inside the
 * policy is planned to a command; a need outside the policy is denied,
 * never widened into it;
 * and adopt refuses a plan the provider never made, so a restarted host
 * never adopts a segment it can't prove is confined.
 */
export async function checkSandboxProvider(f: SandboxFixture): Promise<void> {
  const p = f.provider;
  const owner: ResourceOwner = {
    scope_id: "conformance-scope",
    work_id: "conformance-work",
    execution_id: "conformance-execution",
  };
  const plan = await p
    .plan(owner, f.policy, f.needs, f.launch)
    .catch((err) => fail(`plan: ${String(err)}`));
  if (!plan.argv?.length) fail("plan: no command");
  await refused(
    "plan with a need outside the policy",
    p.plan(owner, f.policy, f.denied, f.launch),
    Code.SandboxDenied,
  );
  await refused(
    "adopt of a plan the provider never made",
    p.adopt(
      {
        argv: ["true"],
        digest: "certify-unknown",
        data: { schema: "certify.unknown.v1", data: {} },
      },
      0,
      0,
    ),
  );
}

/** A tunnel provider to check, with a config it runs and one validate must refuse. */
export interface TunnelFixture {
  provider: TestTunnelProvider;
  config: unknown;
  refused: unknown;
  /**
   * Whether a request to the published URL reaches the listener from
   * here, as it does for a tunnel that runs on this machine: the check
   * then serves the address itself and fetches through the tunnel.
   */
  reachable?: boolean;
}

/**
 * Checks the tunnel contract the host relies on (extension.TunnelProvider,
 * tunnels.policy): validate accepts the config and refuses the refused
 * one; a run publishes a URL the host can point webhooks at; and, for a
 * reachable tunnel, a request to it reaches the address the host gave and
 * nothing else.
 */
export async function checkTunnelProvider(f: TunnelFixture): Promise<void> {
  const p = f.provider;
  await p
    .validate(f.config)
    .catch((err) => fail(`validate refused the config: ${String(err)}`));
  await refused("validate of the refused config", p.validate(f.refused));
  const token = randomBytes(8).toString("hex");
  const listener = createServer((req: IncomingMessage, res: ServerResponse) => {
    // Plain text: the echoed path is never read as markup.
    res.writeHead(200, {
      "Content-Type": "text/plain; charset=utf-8",
      "X-Content-Type-Options": "nosniff",
    });
    res.end(`${token} ${req.url ?? ""}`);
  });
  await new Promise<void>((resolve) =>
    listener.listen(0, "127.0.0.1", () => resolve()),
  );
  const addr = `127.0.0.1:${(listener.address() as AddressInfo).port}`;
  const run = p.start(addr, f.config);
  try {
    const next = () =>
      run.next().catch((err) => fail(`the run's URL: ${String(err)}`));
    let url = await next();
    while (url === "") url = await next();
    if (!checkPublicURL(url))
      fail(`the run published ${show(url)}, which the host refuses`);
    if (f.reachable) {
      const got = await fetch(new URL("/conformance/hook", url)).then(
        (r) => r.text(),
        (err: unknown) => fail(`a request to ${url}: ${String(err)}`),
      );
      if (got !== `${token} /conformance/hook`)
        fail(
          `a request through the tunnel reached ${show(got)}, not the listener at ${addr}`,
        );
    }
  } finally {
    await run.stop();
    listener.closeAllConnections();
    await new Promise<void>((resolve) => listener.close(() => resolve()));
  }
}
