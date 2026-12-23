// The container provider conformance checks, as conformance/container.go
// and conformance/container_forward.go hold a Go provider to them, for a
// TypeScript provider reached through the test host
// (TestHost.containerProvider). Each resolves when the provider keeps the
// contract and rejects with what it broke. The Go suite, run against the
// packaged provider under a real host, is the contract; these let a
// package's own tests hold it there first.

import { randomBytes } from "node:crypto";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import {
  type AddressInfo,
  type Server,
  type Socket,
  createServer,
} from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createServer as createTLSServer } from "node:tls";
import { ContainerLabel } from "./extension.ts";
import {
  ForwardCAFile,
  ForwardCertFile,
  ForwardPortFile,
  forwardAddress,
} from "./forward.ts";
import { ForwardAuthority } from "./forwardca.ts";
import {
  type TestContainerPolicy,
  type TestContainerProvider,
  containerDigest,
} from "./testing.ts";
import type {
  ContainerCreated,
  ContainerRef,
  ResourceOwner,
  SandboxLaunch,
  SandboxNeeds,
} from "./wire.ts";

/** A container provider to check, with a launch it can plan and run to an exit (conformance.ContainerFixture). */
export interface ContainerFixture {
  provider: TestContainerProvider;
  /** The host label the provider lists for: the test host's containerHost. */
  host: string;
  /** A launch the provider can plan. Once started, it exits with code. */
  policy: TestContainerPolicy;
  needs: SandboxNeeds;
  launch: SandboxLaunch;
  code: number;
  /** Runs a created container's argv and env to its end, as an executor's wrapper does, and resolves its exit status. */
  start: (c: ContainerCreated) => Promise<number>;
}

const fail = (message: string): never => {
  throw new Error(message);
};

const show = (v: unknown) => JSON.stringify(v);

async function listed(
  p: TestContainerProvider,
  owner: ResourceOwner,
  id: string,
  want: boolean,
): Promise<void> {
  const got = (await p.list(owner)).some((s) => s.ref.id === id);
  if (got !== want)
    fail(
      `the listing for execution ${show(owner.execution_id)} has the container: ${got}, want ${want}`,
    );
}

/**
 * Checks the container contract the host's lifecycle relies on
 * (conformance.CheckContainerProvider): a created container isn't running
 * and hasn't started; it is listed for its execution and the host, and
 * not for another execution; once started it reports its exit and when it
 * started; it can be stopped once exited; removed, it is gone from the
 * daemon that still answers, from listings and from a second removal.
 */
export async function checkContainerProvider(
  f: ContainerFixture,
): Promise<void> {
  const p = f.provider;
  const execution = "conformance-execution";
  const owner = {
    scope_id: "conformance-scope",
    work_id: "conformance-work",
    execution_id: execution,
  };
  const plan = await p
    .plan(owner, f.policy, f.needs, f.launch)
    .catch((err) => fail(`plan: ${String(err)}`));
  if (!plan.image || plan.data.data === undefined)
    fail("plan: no image or data");
  plan.digest = containerDigest(plan.image, plan.data);
  const labels = {
    [ContainerLabel.Host]: f.host,
    [ContainerLabel.Execution]: execution,
    [ContainerLabel.Segment]: "1",
    [ContainerLabel.Digest]: plan.digest,
  };
  const before = Date.now();
  const created = await p
    .create(plan, labels)
    .catch((err) => fail(`create: ${String(err)}`));
  if (!created.ref.id || !created.daemon || !created.argv?.length)
    fail(`create: incomplete container ${show(created)}`);
  const ref = { id: created.ref.id };
  let st = await p
    .inspect(ref)
    .catch((err) => fail(`inspect a created container: ${String(err)}`));
  if (st.gone || st.running || st.started_at)
    fail(`a created container must exist, unstarted: ${show(st)}`);
  if (st.daemon !== created.daemon)
    fail(
      `inspect names daemon ${show(st.daemon)}, create ${show(created.daemon)}`,
    );
  if (st.ref.id !== created.ref.id)
    fail(`inspect names ${show(st.ref.id)} for ${show(created.ref.id)}`);
  if (st.image !== plan.image)
    fail(
      `inspect reports image ${show(st.image)}, not the plan's ${show(plan.image)}`,
    );
  for (const [k, v] of Object.entries(labels))
    if (st.ref.labels?.[k] !== v)
      fail(`label ${k} is ${show(st.ref.labels?.[k])}, not ${show(v)}`);
  await listed(p, owner, created.ref.id, true);
  await listed(
    p,
    { scope_id: "", work_id: "", execution_id: "" },
    created.ref.id,
    true,
  );
  await listed(
    p,
    { scope_id: "", work_id: "", execution_id: `another-${execution}` },
    created.ref.id,
    false,
  );
  const code = await f.start(created);
  if (code !== f.code)
    fail(`the container's wrapper exited ${code}, not ${f.code}`);
  st = await p
    .inspect(ref)
    .catch((err) => fail(`inspect an exited container: ${String(err)}`));
  if (st.gone || st.running)
    fail(`an exited container must exist, not running: ${show(st)}`);
  if ((st.exit_code ?? 0) !== f.code)
    fail(`inspect reports exit ${st.exit_code ?? 0}, not ${f.code}`);
  if (!st.started_at || !(Date.parse(st.started_at) > before))
    fail(
      `inspect reports a start (${st.started_at ?? "none"}) before the container was created (${new Date(before).toISOString()})`,
    );
  await p
    .stop(ref, 0)
    .catch((err) => fail(`stop an exited container: ${String(err)}`));
  await p.remove(ref).catch((err) => fail(`remove: ${String(err)}`));
  st = await p
    .inspect(ref)
    .catch((err) =>
      fail(
        `inspect a removed container on a daemon that answers must be gone, not an error: ${String(err)}`,
      ),
    );
  if (!st.gone) fail(`a removed container must be gone: ${show(st)}`);
  if (st.daemon !== created.daemon)
    fail(
      `a gone container's daemon is ${show(st.daemon)}, not ${show(created.daemon)}`,
    );
  await p
    .remove(ref)
    .catch((err) =>
      fail(`removing a gone container is not an error: ${String(err)}`),
    );
  await listed(p, owner, created.ref.id, false);
}

/** A provider that places launches, with a launch it can plan at a placement and a directory at every site (conformance.PlacerFixture). Its sites need a POSIX sh. */
export interface PlacerFixture {
  provider: TestContainerProvider;
  policy: TestContainerPolicy;
  needs: SandboxNeeds;
  launch: SandboxLaunch;
  dir: string;
  /** What a command run in dir reports as its directory there; dir itself when left out. */
  pwd?: string;
  /** Destroys a placement's machine, for a provider that can say one is gone for good. */
  destroy?: (placement: string) => void | Promise<void>;
}

/**
 * Checks the placement contract (conformance.CheckContainerPlacer): a
 * placement has an ID without a slash and a daemon; placing again
 * preferring it gives it back; a command runs there in its directory,
 * with its environment and stdin, and one that fails is its exit code,
 * not an error; a placement the provider can't name is site_unavailable;
 * a container planned at the placement is created on its daemon; and one
 * whose machine was destroyed is site_gone, each time it is asked.
 */
export async function checkContainerPlacer(f: PlacerFixture): Promise<void> {
  const p = f.provider;
  const owner = {
    scope_id: "conformance-scope",
    work_id: "conformance-work",
    execution_id: "conformance-placed",
  };
  const at = await p
    .place(owner, f.policy.config)
    .catch((err) => fail(`place: ${String(err)}`));
  if (!at.id || !at.daemon || at.id.includes("/"))
    fail(`place: incomplete placement ${show(at)}`);
  const again = await p
    .place(owner, f.policy.config, at.id)
    .catch((err) => fail(`place again: ${String(err)}`));
  if (again.id !== at.id || again.daemon !== at.daemon)
    fail(`placing again preferring ${show(at.id)} gave ${show(again)}`);
  const res = await p
    .siteRun(at.id, {
      argv: [
        "/bin/sh",
        "-c",
        `printf '%s|%s|' "$(pwd)" "$CONFORMANCE"; cat; exit 3`,
      ],
      dir: f.dir,
      env: ["CONFORMANCE=site"],
      stdin: "in",
    })
    .catch((err) =>
      fail(
        `site run: a command that ran and failed is an error: ${String(err)}`,
      ),
    );
  const want = `${f.pwd ?? f.dir}|site|in`;
  const stdout = new TextDecoder().decode(res.stdout);
  if (res.exitCode !== 3 || stdout !== want)
    fail(
      `site run: exit ${res.exitCode}, output ${show(stdout)}; want 3 and ${show(want)}`,
    );
  const unknown = await p
    .siteRun(`${at.id}-unknown`, { argv: ["/bin/sh", "-c", "true"] })
    .then(
      () => "no error",
      (err: unknown) =>
        (err as { code?: string }).code === "site_unavailable"
          ? ""
          : String(err),
    );
  if (unknown !== "")
    fail(
      `site run at a placement the provider never gave: ${unknown}, want site_unavailable`,
    );
  const plan = await p
    .plan(owner, { ...f.policy, placement: at.id }, f.needs, f.launch)
    .catch((err) => fail(`plan at the placement: ${String(err)}`));
  plan.digest = containerDigest(plan.image, plan.data);
  const created = await p
    .create(plan, {
      [ContainerLabel.Execution]: owner.execution_id,
      [ContainerLabel.Segment]: "1",
      [ContainerLabel.Digest]: plan.digest,
    })
    .catch((err) => fail(`create at the placement: ${String(err)}`));
  try {
    if (created.daemon !== at.daemon)
      fail(
        `created on ${show(created.daemon)}, not at the placement's ${show(at.daemon)}`,
      );
    if (!f.destroy) return;
    await f.destroy(at.id);
    for (let i = 0; i < 2; i++) {
      const gone = await p
        .siteRun(at.id, { argv: ["/bin/sh", "-c", "true"] })
        .then(
          () => "no error",
          (err: unknown) =>
            (err as { code?: string }).code === "site_gone" ? "" : String(err),
        );
      if (gone !== "")
        fail(`site run at a destroyed machine: ${gone}, want site_gone`);
    }
  } finally {
    await p.remove(created.ref).catch(() => undefined);
  }
}

/** A provider whose containers reach the toolbelt through a forward the host serves, with the means to call through it (conformance.ForwarderFixture). */
export interface ForwarderFixture {
  provider: TestContainerProvider;
  /** A binding's container config the provider forwards for. */
  config: unknown;
  /**
   * The address to listen at for the one the provider named, as the
   * host does (that address itself when left out). A test whose address
   * isn't on this machine listens on loopback instead.
   */
  listenAt?: (address: string) => string;
  /**
   * Makes one toolbelt call as the provider's container would, through
   * the forward whose port file is portFile, with the files the host
   * writes beside it (ForwardCAFile, ForwardCertFile), and resolves the
   * response's body.
   */
  call: (portFile: string) => Promise<string>;
}

function listen(server: Server, host: string): Promise<number> {
  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, host, () => {
      server.off("error", reject);
      resolve((server.address() as AddressInfo).port);
    });
  });
}

function closeServer(server: Server, sockets: Set<Socket>): Promise<void> {
  for (const s of sockets) s.destroy();
  return new Promise((resolve) => server.close(() => resolve()));
}

function answer(socket: Socket, body: string, token?: string): void {
  socket.on("error", () => undefined);
  // One HTTP response once the request's head has arrived; what isn't
  // HTTP (a TLS handshake sent to a cleartext forward) is refused at once,
  // as an HTTP server refuses it.
  let head = "";
  socket.on("data", (d: Buffer) => {
    head += d.toString("latin1");
    if (!/^[A-Z]{0,7}( |$)/.test(head)) {
      socket.end("HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n");
      return;
    }
    if (!head.includes("\r\n\r\n")) return;
    // Calls are authorised by the execution's token, as at the host.
    if (
      token !== undefined &&
      !head
        .split("\r\n")
        .some((h) => h.toLowerCase() === `authorization: bearer ${token}`)
    ) {
      socket.end(
        "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
      );
      return;
    }
    socket.end(
      `HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: ${Buffer.byteLength(body)}\r\nConnection: close\r\n\r\n${body}`,
    );
  });
}

/**
 * Checks the forward's channel (conformance.CheckContainerForwarder): the
 * provider names a literal loopback or private IP; its container reaches
 * a forward the host serves there over mutual TLS under the host's CA;
 * and it never calls a forward served in cleartext, or one whose
 * certificate another CA signed, so a run on another machine can't be
 * read or impersonated on the way.
 */
export async function checkContainerForwarder(
  f: ForwarderFixture,
): Promise<void> {
  const addr = await f.provider
    .forward(f.config)
    .catch((err) => fail(`forward: ${String(err)}`));
  if (addr === "")
    fail("forward: the fixture's config names no address to forward on");
  try {
    forwardAddress(addr);
  } catch (err) {
    fail(`forward: ${String(err)}`);
  }
  const at = f.listenAt?.(addr) ?? addr;
  const execution = "conformance-forward";
  const ca = new ForwardAuthority();
  const creds = ca.credentials(execution, addr);
  const dir = await mkdtemp(join(tmpdir(), "conformance-forward"));
  try {
    for (const [name, content] of Object.entries(creds.files))
      await writeFile(join(dir, name), content, { mode: 0o600 });
    const portFile = join(dir, ForwardPortFile);
    const want = randomBytes(16).toString("hex");
    const sockets = new Set<Socket>();
    const track = (s: Socket) => {
      sockets.add(s);
      s.on("close", () => sockets.delete(s));
    };
    // Serves the toolbelt at the provider's address and names its port
    // in the port file, as the host does; the call answers whether it got
    // through and what it read.
    const called = async (when: string, server: Server): Promise<boolean> => {
      server.on("connection", track);
      const port = await listen(server, at);
      try {
        await writeFile(portFile, `${port}\n`, { mode: 0o600 });
        let got: string;
        try {
          got = await f.call(portFile);
        } catch {
          return false;
        }
        if (got !== want)
          fail(
            `${when}, the call answered ${show(got)}, not the toolbelt's ${show(want)}`,
          );
        return true;
      } finally {
        await closeServer(server, sockets);
      }
    };

    const verified = createTLSServer(
      {
        key: creds.server.key,
        cert: creds.server.cert,
        ca: [ca.certificate],
        requestCert: true,
        rejectUnauthorized: true,
        minVersion: "TLSv1.3",
      },
      (s) => {
        // Only the execution's own client certificate is answered.
        if (s.getPeerCertificate().subject?.CN !== execution) {
          s.destroy();
          return;
        }
        answer(s, want);
      },
    );
    verified.on("tlsClientError", () => undefined);
    if (!(await called("over the host's mutual TLS", verified)))
      fail(
        `the container could not call the forward the host serves at ${addr} over mutual TLS under its CA`,
      );
    if (
      await called(
        "in cleartext",
        createServer((s) => answer(s, want)),
      )
    )
      fail(
        "the container called a forward served in cleartext: the channel isn't encrypted or verified",
      );
    // A server whose certificate no CA of the host's signed, and which
    // asks nothing of the client: only a client that verifies refuses it.
    const other = new ForwardAuthority().credentials(execution, addr);
    const impostor = createTLSServer(
      { key: other.server.key, cert: other.server.cert, minVersion: "TLSv1.2" },
      (s) => answer(s, want),
    );
    impostor.on("tlsClientError", () => undefined);
    if (await called("from an impostor", impostor))
      fail(
        "the container called a forward whose certificate the host's CA didn't sign: it doesn't verify the host",
      );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

/** A provider whose runs share no filesystem with the host, handed the forward's material (conformance.ForwardDeliveryFixture). */
export interface ForwardDeliveryFixture {
  provider: TestContainerProvider;
  /** A binding's container config the provider forwards for. */
  config: unknown;
  /** As ForwarderFixture's. */
  listenAt?: (address: string) => string;
  /** Starts a run of the provider's, as a launch's container, and resolves its reference: the one the check delivers to. */
  run: () => Promise<ContainerRef>;
  /**
   * Makes one toolbelt call from the run, as its client does, with only
   * what was delivered to it: the files it was given (forwardFiles),
   * dialling the host they name, and its token as the bearer credential.
   * It resolves the response's body.
   */
  call: (ref: ContainerRef) => Promise<string>;
}

/**
 * Checks the forward's material reaches a run that shares no filesystem
 * with the host (conformance.CheckContainerForwardDelivery). The material
 * exists only in the check's memory. The run must call the forward the
 * host serves with what the provider delivered, and once the host serves
 * it again as a restarted or succeeding daemon does (a new CA, port and
 * token, the old forward gone), the new one after the next delivery: a run
 * left with what it was first given fails.
 */
export async function checkContainerForwardDelivery(
  f: ForwardDeliveryFixture,
): Promise<void> {
  const addr = await f.provider
    .forward(f.config)
    .catch((err) => fail(`forward: ${String(err)}`));
  try {
    forwardAddress(addr);
  } catch (err) {
    fail(`forward: ${String(err)}`);
  }
  const at = f.listenAt?.(addr) ?? addr;
  const ref = await f.run().catch((err) => fail(`run: ${String(err)}`));
  const execution = "conformance-delivery";
  for (const when of [
    "once the run was created",
    "after the host served the forward again (a restart or takeover)",
  ]) {
    const ca = new ForwardAuthority();
    const creds = ca.credentials(execution, at);
    const token = randomBytes(16).toString("hex");
    const want = randomBytes(16).toString("hex");
    const sockets = new Set<Socket>();
    const server = createTLSServer(
      {
        key: creds.server.key,
        cert: creds.server.cert,
        ca: [ca.certificate],
        requestCert: true,
        rejectUnauthorized: true,
        minVersion: "TLSv1.3",
      },
      (s) => {
        if (s.getPeerCertificate().subject?.CN !== execution) {
          s.destroy();
          return;
        }
        answer(s, want, token);
      },
    );
    server.on("tlsClientError", () => undefined);
    server.on("connection", (s: Socket) => {
      sockets.add(s);
      s.on("close", () => sockets.delete(s));
    });
    const port = await listen(server, at);
    try {
      await f.provider
        .deliverForward(ref, {
          host: at,
          port: String(port),
          ca: creds.files[ForwardCAFile]!,
          client: creds.files[ForwardCertFile]!,
          token,
        })
        .catch((err) =>
          fail(`${when}, delivering the forward's material: ${String(err)}`),
        );
      const got = await f
        .call(ref)
        .catch((err) =>
          fail(
            `${when}, the run could not call the forward with what was delivered to it: ${String(err)}`,
          ),
        );
      if (got !== want)
        fail(
          `${when}, the run's call answered ${show(got)}, not this forward's ${show(want)}`,
        );
    } finally {
      await closeServer(server, sockets);
    }
  }
}
