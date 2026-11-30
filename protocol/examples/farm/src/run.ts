// The run helper, the argv create gives the executor's wrapper: it starts
// the container's run on its machine attached, relays the run's toolbelt
// to the host over the forward's mutual TLS, passes the host's signals on,
// records the run's exit and exits with it. A real provider's helper does
// the same across the network: the run's machine reaches the host only
// through the forward, so the relay is all that crosses.

import { spawn } from "node:child_process";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { type Socket, connect, createServer } from "node:net";
import { dirname, join } from "node:path";
import { ForwardPortFile, dialForward } from "@open-conduit/sdk";
import { type Box, write } from "./farm.ts";

/**
 * Reaches the host's forward for the run's toolbelt. dialForward verifies
 * the host and presents the execution's certificate, and never falls
 * back to cleartext; the cleartext mode, a negative control, does.
 */
export async function dial(
  portFile: string,
  host: string,
  cleartext = false,
): Promise<Socket> {
  try {
    return await dialForward(portFile, host);
  } catch (err) {
    if (!cleartext) throw err;
    const port = Number((await readFile(portFile, "utf8")).trim());
    return new Promise((resolve, reject) => {
      const s = connect(port, host, () => resolve(s));
      s.once("error", reject);
    });
  }
}

/** One toolbelt call, GET /, through the forward: the response's body. */
export async function call(
  portFile: string,
  host: string,
  cleartext = false,
): Promise<string> {
  const s = await dial(portFile, host, cleartext);
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    s.on("data", (d: Buffer) => chunks.push(d));
    s.on("error", reject);
    s.on("end", () => {
      const text = Buffer.concat(chunks).toString();
      const at = text.indexOf("\r\n\r\n");
      if (!/^HTTP\/1\.[01] 200 /.test(text) || at < 0)
        reject(new Error("the toolbelt didn't answer"));
      else resolve(text.slice(at + 4));
    });
    s.write("GET / HTTP/1.1\r\nHost: toolbelt\r\nConnection: close\r\n\r\n");
  });
}

/** Serves the run's toolbelt socket on its machine, each connection relayed to the host's forward. */
async function relay(
  r: Box,
  socket: string,
  cleartext: boolean,
): Promise<() => Promise<void>> {
  const portFile = join(dirname(r.toolbelt), ForwardPortFile);
  await rm(socket, { force: true });
  const server = createServer((local) => {
    local.on("error", () => undefined);
    dial(portFile, r.forward, cleartext).then(
      (remote) => {
        remote.on("error", () => local.destroy());
        local.pipe(remote).pipe(local);
      },
      () => local.destroy(),
    );
  });
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(socket, () => resolve());
  });
  return () => new Promise((resolve) => server.close(() => resolve()));
}

/** Runs the container recorded in file to its end and resolves its exit status. */
export async function run(file: string, cleartext = false): Promise<number> {
  const r = JSON.parse(await readFile(file, "utf8")) as Box;
  if (r.startedAt !== undefined) {
    process.stderr.write("farm: the container has started already\n");
    return 125;
  }
  const env = Object.fromEntries(
    r.launch.env.map((e) => {
      const at = e.indexOf("=");
      return [e.slice(0, at), e.slice(at + 1)];
    }),
  );
  let close = async () => {};
  if (r.forward !== "" && r.toolbelt !== "") {
    // In the machine's runtime directory, kept short: a socket's path has
    // a limit of about a hundred bytes.
    const runtime = await mkdtemp("/tmp/farm-");
    const socket = join(runtime, "toolbelt.sock");
    const stop = await relay(r, socket, cleartext);
    close = async () => {
      await stop();
      await rm(runtime, { recursive: true, force: true });
    };
    env.OS_ENDPOINT = socket;
  }
  const child = spawn(r.launch.argv[0]!, r.launch.argv.slice(1), {
    cwd: r.launch.dir || "/",
    env,
    stdio: "inherit",
  });
  // Listened for at once: a run that ends while the record is written
  // must still be seen to end.
  const exited = new Promise<number>((resolve) =>
    child.once("exit", (code, signal) =>
      resolve(code ?? 128 + (signal === "SIGKILL" ? 9 : 15)),
    ),
  );
  const started = await new Promise<boolean>((resolve) => {
    child.once("spawn", () => resolve(true));
    child.once("error", () => resolve(false));
  });
  if (!started) {
    await close();
    await write(file, {
      ...r,
      startedAt: new Date().toISOString(),
      exitCode: 127,
    });
    return 127;
  }
  await write(file, {
    ...r,
    pid: child.pid!,
    startedAt: new Date().toISOString(),
  });
  for (const sig of ["SIGTERM", "SIGINT", "SIGHUP"] as const)
    process.on(sig, () => child.kill(sig));
  const code = await exited;
  await close();
  const now = JSON.parse(
    await readFile(file, "utf8").catch(() => "null"),
  ) as Box | null;
  // Removed while it ran: there is nothing left to record.
  if (now !== null) await write(file, { ...now, exitCode: code });
  return code;
}
