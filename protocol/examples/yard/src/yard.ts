// yard: scratch workspaces, a fence for the runs that use them, and a gate
// to the webhook listener, in one TypeScript package.
//
//   - yard, a resource provider: a directory under the type's state
//     directory for each lease (one per execution in mode fresh, per Work in
//     mode work, per scope in mode shared), recorded before it is made, with
//     an optional setup command run in it on first acquisition.
//   - yard-fence, a sandbox provider: it runs a launch through this package's
//     own helper (yard-extension fence), which starts the command with only
//     the environment variables its policy names, after refusing any need to
//     write outside the policy's directories or to reach the network when
//     the policy doesn't allow it. It is an example of the contract, not a
//     confinement: nothing stops the command writing elsewhere once it runs.
//     A real sandbox provider enforces its plan with the platform's
//     sandbox, as srt does.
//   - yard-gate, a tunnel provider: a TCP relay on a loopback port to the
//     listener's address, publishing its own URL, or the public_url an
//     operator's proxy in front of it answers on.

import { spawn } from "node:child_process";
import { createHmac, randomBytes, timingSafeEqual } from "node:crypto";
import {
  mkdir,
  readFile,
  readdir,
  rename,
  rm,
  writeFile,
} from "node:fs/promises";
import { type AddressInfo, type Socket, connect, createServer } from "node:net";
import { join } from "node:path";
import {
  Code,
  ConfigError,
  ProtocolError,
  type ReconcileReport,
  type ResourceOut,
  type ResourceOwner,
  ResourceSetupError,
  type ResourceSpare,
  type ResourceUnsaved,
  SandboxSignals,
  checkPublicURL,
  extension,
  t,
} from "@open-conduit/sdk";

export interface Options {
  /** The command that runs this package, whose fence mode starts a fenced launch. */
  helper: string[];
  /** The negative control: every check passes and any plan is adopted. */
  loose?: boolean;
  /** The manifest's command (default ["yard-extension"]). */
  command?: string[];
}

const workspaceConfig = t.object({
  mode: t.optional(t.enum(["fresh", "work", "shared"])),
  setup: t.optional(t.array(t.string())),
});

const fenceConfig = t.object({
  write: t.optional(t.array(t.string())),
  env: t.optional(t.array(t.string())),
  network: t.optional(t.boolean()),
});

const gateConfig = t.object({
  bind: t.optional(t.string()),
  public_url: t.optional(t.string()),
});

/** One lease: the owners that hold it, and whether its setup has run. */
interface Lease {
  ref: string;
  mode: string;
  holders: ResourceOwner[];
  ready: boolean;
}

/** The leases, by the key acquiring them again finds them under. */
type Leases = Record<string, Lease>;

const sameWork = (a: ResourceOwner, b: ResourceOwner) =>
  a.scope_id === b.scope_id && a.work_id === b.work_id;

function leaseKey(o: ResourceOwner, mode: string): string {
  switch (mode) {
    case "shared":
      return `${o.scope_id}/shared`;
    case "work":
      return `${o.scope_id}/${o.work_id}/work`;
  }
  return `${o.scope_id}/${o.work_id}/${o.execution_id}/fresh`;
}

/** The yard's records in a state directory, one change at a time. */
class Yard {
  readonly #dir: string;
  #queue: Promise<unknown> = Promise.resolve();

  constructor(dir: string) {
    this.#dir = dir;
  }

  workspace(ref: string): string {
    return join(this.#dir, "ws", ref);
  }

  get workspaces(): string {
    return join(this.#dir, "ws");
  }

  /** Runs fn with the leases, writing them back (by a rename) when it changes them. */
  with<R>(fn: (leases: Leases) => Promise<R> | R): Promise<R> {
    const run = this.#queue.then(async () => {
      const file = join(this.#dir, "leases.json");
      let leases: Leases = {};
      try {
        leases = JSON.parse(await readFile(file, "utf8")) as Leases;
      } catch (err) {
        if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err;
      }
      const before = JSON.stringify(leases);
      const out = await fn(leases);
      const after = JSON.stringify(leases);
      if (after !== before) {
        await mkdir(this.#dir, { recursive: true });
        const tmp = `${file}.${randomBytes(4).toString("hex")}`;
        await writeFile(tmp, after);
        await rename(tmp, file);
      }
      return out;
    });
    this.#queue = run.catch(() => undefined);
    return run;
  }
}

/** Runs argv in dir with only env, collecting its output. */
function runSetup(
  argv: string[],
  dir: string,
  env: Record<string, string>,
): Promise<{ code: number; output: string }> {
  return new Promise((resolve) => {
    let output = "";
    const child = spawn(argv[0]!, argv.slice(1), {
      cwd: dir,
      env,
      stdio: ["ignore", "pipe", "pipe"],
    });
    child.stdout.on("data", (b: Buffer) => (output += b.toString()));
    child.stderr.on("data", (b: Buffer) => (output += b.toString()));
    child.on("error", (err) =>
      resolve({ code: 127, output: `${output}${err.message}\n` }),
    );
    child.on("close", (code) => resolve({ code: code ?? 1, output }));
  });
}

async function isEmpty(dir: string): Promise<boolean | undefined> {
  try {
    return (await readdir(dir)).length === 0;
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === "ENOENT") return true;
    return undefined;
  }
}

/** A loopback host: 127.0.0.0/8, ::1 or localhost. */
function loopback(host: string): boolean {
  return (
    host === "localhost" || host === "::1" || /^127\.\d+\.\d+\.\d+$/.test(host)
  );
}

/** host:port, or [v6]:port, with a port from 0 to 65535. */
function splitAddress(
  addr: string,
): { host: string; port: number } | undefined {
  const m = /^(?:\[([^\]]+)\]|([^:]+)):(\d{1,5})$/.exec(addr);
  const port = Number(m?.[3]);
  if (m === null || !(port >= 0 && port <= 65535)) return undefined;
  return { host: m[1] ?? m[2]!, port };
}

/** Whether every path p needs to write is one of allowed or beneath one. */
function within(p: string, allowed: string[]): boolean {
  return allowed.some(
    (a) => p === a || p.startsWith(a.endsWith("/") ? a : `${a}/`),
  );
}

/** Whether pid names a live process. */
function alive(pid: number): boolean {
  if (!(pid > 0)) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return (err as NodeJS.ErrnoException).code === "EPERM";
  }
}

export function build(o: Options) {
  const yards = new Map<string, Yard>();
  // The type's own state directory, so its leases outlive a move of the
  // provider in or out of process; a host that names none gets one under
  // the extension's.
  const yard = (ctx: { dir: string; stateDir: string }) => {
    const dir = ctx.dir || join(ctx.stateDir, "resources", "yard");
    let y = yards.get(dir);
    if (y === undefined) yards.set(dir, (y = new Yard(dir)));
    return y;
  };
  const resource = (y: Yard, l: Lease): ResourceOut => {
    const dir = y.workspace(l.ref);
    return {
      kind: "directory",
      ref: l.ref,
      dir,
      data: { schema: "yard.lease.v1", data: { mode: l.mode } },
      summary: `${l.mode} workspace ${l.ref}`,
      // A sandbox using it may write its directory and nothing of the yard's.
      sandbox: { write: [dir] },
    };
  };
  // The fence's key, made once in the state directory. Each plan carries a
  // seal under it over its argv and policy, so adopt proves a recovered
  // run's plan is one the fence made without keeping a record per launch.
  const keys = new Map<string, Promise<Buffer>>();
  const fenceKey = (stateDir: string) => {
    let k = keys.get(stateDir);
    if (k === undefined) {
      const file = join(stateDir, "fence.key");
      k = readFile(file).catch(async (err: NodeJS.ErrnoException) => {
        if (err.code !== "ENOENT") throw err;
        await mkdir(stateDir, { recursive: true });
        // wx: a key another call wrote first wins, and is the one read.
        await writeFile(file, randomBytes(32), {
          mode: 0o600,
          flag: "wx",
        }).catch((e: NodeJS.ErrnoException) => {
          if (e.code !== "EEXIST") throw e;
        });
        return readFile(file);
      });
      keys.set(stateDir, k);
      k.catch(() => keys.delete(stateDir));
    }
    return k;
  };
  const seal = (key: Buffer, argv: unknown, policy: unknown) =>
    createHmac("sha256", key).update(JSON.stringify({ argv, policy })).digest();

  return extension("yard", {
    version: "0.1.0",
    title: "Yard",
    summary:
      "Scratch workspaces, a fence for the runs that use them, and a gate to the webhook listener.",
    command: o.command ?? ["yard-extension"],
  })
    .resourceProvider("yard", {
      modes: ["fresh", "work", "shared"],
      config: workspaceConfig,
      fields: [
        {
          name: "mode",
          help: "Whose the workspace is: one execution's (fresh), one Work's across its attempts (work), or the scope's (shared).",
          default: "fresh",
          options: ["fresh", "work", "shared"],
        },
        {
          name: "setup",
          help: "A command, as its arguments, run in a new workspace before its first use.",
        },
      ],
      settings: [{ field: "mode", type: "string", default: "fresh" }],
      validate: (c) => {
        if (c.setup !== undefined && c.setup.length === 0)
          throw new ConfigError(
            "/setup",
            "empty",
            "setup is a command and its arguments; leave it out for none",
          );
      },
      modeDefault: (c) => c.mode ?? "",
      sandboxWorkspace: (c, mode) => {
        if (o.loose) return;
        if ((mode || c.mode) === "shared")
          throw new Error(
            "a shared workspace is written by other runs outside the sandbox; use mode work or fresh",
          );
        if (c.setup !== undefined)
          throw new Error(
            "setup runs outside the sandbox; leave it out to use this workspace in one",
          );
      },
      acquire: async (a, ctx) => {
        const y = yard(ctx);
        const mode = a.mode || a.config.mode || "fresh";
        // Recorded before anything is made, so a crash leaves a lease
        // reconcile finds.
        const lease = await y.with((leases) => {
          const key = leaseKey(a.owner, mode);
          const l = (leases[key] ??= {
            ref: `${mode}-${randomBytes(6).toString("hex")}`,
            mode,
            holders: [],
            ready: a.config.setup === undefined,
          });
          if (!l.holders.some((h) => h.execution_id === a.owner.execution_id))
            l.holders.push(a.owner);
          return structuredClone(l);
        });
        const dir = y.workspace(lease.ref);
        await mkdir(dir, { recursive: true });
        if (lease.ready) return resource(y, lease);
        const ran = await runSetup(a.config.setup!, dir, {
          PATH: process.env.PATH ?? "/usr/bin:/bin",
          ...a.hostEnv,
        });
        a.log(ran.output);
        if (ran.code !== 0)
          throw new ResourceSetupError(
            resource(y, lease),
            `setup exited ${ran.code}`,
          );
        await y.with((leases) => {
          const l = leases[leaseKey(a.owner, mode)];
          if (l !== undefined) l.ready = true;
        });
        return resource(y, lease);
      },
      lookup: async (owner, ref, ctx) => {
        const y = yard(ctx);
        const l = await y.with((leases) =>
          Object.values(leases).find(
            (l) =>
              l.ref === ref &&
              // A fresh lease is its execution's alone; work and shared
              // leases are the Work's.
              l.holders.some((h) =>
                l.mode === "fresh"
                  ? sameWork(h, owner) && h.execution_id === owner.execution_id
                  : sameWork(h, owner),
              ),
          ),
        );
        if (l === undefined)
          throw new ProtocolError(
            Code.ResourceNotFound,
            "no lease of the owner's by that reference",
          );
        return resource(y, l);
      },
      reconcile: async (status, ctx) => {
        const y = yard(ctx);
        const report: ReconcileReport = {
          active: 0,
          released: 0,
          removed: 0,
          retained: 0,
          attention: [],
        };
        await y.with(async (leases) => {
          for (const [key, l] of Object.entries(leases)) {
            const holders: ResourceOwner[] = [];
            for (const h of l.holders) {
              const st = await status(h);
              const done =
                l.mode === "fresh"
                  ? st.known && st.executionDone
                  : st.known && st.workDone;
              if (!done) holders.push(h);
              if (!st.known)
                report.attention!.push({
                  ref: l.ref,
                  mode: l.mode,
                  state: "owner_unknown",
                });
            }
            l.holders = holders;
            // A shared workspace stays for the next run; the rest go once
            // nobody holds them.
            if (holders.length > 0 || l.mode === "shared") {
              report.active++;
              continue;
            }
            delete leases[key];
            report.released++;
            await rm(y.workspace(l.ref), { recursive: true, force: true });
            report.removed++;
          }
        });
        return report;
      },
      sweep: async (status, ctx) => {
        const y = yard(ctx);
        const removed: ResourceSpare[] = [];
        const kept: ResourceSpare[] = [];
        await y.with(async (leases) => {
          const held = new Set<string>();
          for (const [key, l] of Object.entries(leases)) {
            held.add(l.ref);
            if (l.mode === "shared") continue;
            const known = await Promise.all(
              l.holders.map(async (h) => (await status(h)).known),
            );
            if (known.some(Boolean)) continue;
            const empty = await isEmpty(y.workspace(l.ref));
            if (empty !== true) {
              kept.push({
                ref: l.ref,
                mode: l.mode,
                spare: "owner_unknown",
                kept: empty === undefined ? "unreadable" : "uncommitted",
              });
              continue;
            }
            delete leases[key];
            await rm(y.workspace(l.ref), { recursive: true, force: true });
            removed.push({ ref: l.ref, mode: l.mode, spare: "owner_unknown" });
          }
          // Directories no lease holds: what a crash between the record and
          // its removal left.
          let names: string[] = [];
          try {
            names = await readdir(y.workspaces);
          } catch {}
          for (const ref of names) {
            if (held.has(ref)) continue;
            if ((await isEmpty(y.workspace(ref))) !== true) {
              kept.push({ ref, spare: "orphaned", kept: "uncommitted" });
              continue;
            }
            await rm(y.workspace(ref), { recursive: true, force: true });
            removed.push({ ref, spare: "orphaned" });
          }
        });
        return { removed, kept };
      },
      unsaved: async (ctx) => {
        const y = yard(ctx);
        const out: ResourceUnsaved[] = [];
        await y.with(async (leases) => {
          for (const l of Object.values(leases)) {
            if (l.mode === "shared") continue;
            const empty = await isEmpty(y.workspace(l.ref));
            if (empty !== true)
              out.push({
                ref: l.ref,
                mode: l.mode,
                path: y.workspace(l.ref),
                kept: empty === undefined ? "unreadable" : "uncommitted",
              });
          }
        });
        return out;
      },
    })
    .sandboxProvider("yard-fence", {
      config: o.loose ? undefined : fenceConfig,
      validate: (c) => {
        if (o.loose) return;
        for (const [i, w] of (c.write ?? []).entries())
          if (!w.startsWith("/"))
            throw new ConfigError(
              `/write/${i}`,
              "not_absolute",
              "a directory the fence lets a launch write is an absolute path",
            );
        for (const [i, name] of (c.env ?? []).entries())
          if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(name))
            throw new ConfigError(
              `/env/${i}`,
              "not_a_name",
              "an environment variable the fence passes is named by letters, digits and underscores",
            );
      },
      plan: async (r, ctx) => {
        const c = r.config as Partial<{
          write: string[];
          env: string[];
          network: boolean;
        }>;
        const p = r.paths;
        const allowed = [
          ...(c.write ?? []),
          ...[p.workspace, p.run, p.home].filter((x): x is string => !!x),
        ];
        if (!o.loose) {
          const outside = (r.needs.write ?? []).find(
            (w) => !within(w, allowed),
          );
          if (outside !== undefined)
            throw new ProtocolError(
              Code.SandboxDenied,
              "the launch needs to write outside the fence's directories",
            );
          if ((r.needs.hosts ?? []).length > 0 && !c.network)
            throw new ProtocolError(
              Code.SandboxDenied,
              "the launch needs the network, which the fence doesn't allow",
            );
        }
        const argv = r.launch.argv ?? [];
        if (argv.length === 0)
          throw new ProtocolError(
            Code.SandboxUnavailable,
            "the launch has no command",
          );
        const keep = [...new Set(["PATH", ...(c.env ?? [])])].sort();
        const planArgv = [...o.helper, "fence", keep.join(","), "--", ...argv];
        const policy = {
          write: allowed,
          env: keep,
          network: c.network === true,
        };
        const plan = {
          argv: planArgv,
          signals: SandboxSignals.Term,
          summary: `writes ${allowed.join(", ") || "nothing"}; keeps ${keep.join(", ")}${c.network ? "; network" : ""}`,
          data: {
            schema: "yard.fence.v1",
            data: {
              ...policy,
              seal: seal(
                await fenceKey(ctx.stateDir),
                planArgv,
                policy,
              ).toString("hex"),
            },
          },
        };
        return plan;
      },
      adopt: async (r, ctx) => {
        if (o.loose) return;
        const d = (r.plan.data?.data ?? {}) as Record<string, unknown>;
        const got = Buffer.from(
          typeof d.seal === "string" ? d.seal : "",
          "hex",
        );
        const want = seal(await fenceKey(ctx.stateDir), r.plan.argv, {
          write: d.write,
          env: d.env,
          network: d.network,
        });
        if (got.length !== want.length || !timingSafeEqual(got, want))
          throw new ProtocolError(
            Code.NotAdoptable,
            "not a plan this fence made",
          );
        // The fenced command runs as the helper's child: the wrapper, and
        // the root when it still runs, must be there to prove it.
        if (!alive(r.parent) || (r.root !== 0 && !alive(r.root)))
          throw new ProtocolError(Code.NotAdoptable, "the fenced run is gone");
      },
    })
    .tunnelProvider("yard-gate", {
      config: o.loose ? undefined : gateConfig,
      fields: [
        {
          name: "bind",
          help: "The loopback address the relay listens on, host:port (port 0 picks one).",
          default: "127.0.0.1:0",
        },
        {
          name: "public_url",
          help: "The URL a proxy in front of the relay answers on, published instead of the relay's own.",
        },
      ],
      validate: (c) => {
        if (o.loose) return;
        const at = c.bind === undefined ? undefined : splitAddress(c.bind);
        if (c.bind !== undefined && (at === undefined || !loopback(at.host)))
          throw new ConfigError(
            "/bind",
            "not_loopback",
            "the relay listens on a loopback address, host:port",
          );
        if (c.public_url !== undefined && !checkPublicURL(c.public_url))
          throw new ConfigError(
            "/public_url",
            "not_public",
            "a public URL is an http(s) URL with a host and no credentials",
          );
      },
      run: async (r, publish, ctx) => {
        const c = r.config as Partial<{ bind: string; public_url: string }>;
        const bind = splitAddress(c.bind ?? "127.0.0.1:0");
        const to = splitAddress(r.addr);
        if (bind === undefined || to === undefined)
          throw new ProtocolError(
            Code.Invalid,
            "the gate can't read its addresses",
          );
        const sockets = new Set<Socket>();
        const relay = createServer((sock) => {
          const up = connect(to.port, to.host);
          for (const s of [sock, up]) {
            sockets.add(s);
            s.on("close", () => sockets.delete(s));
            s.on("error", () => {
              sock.destroy();
              up.destroy();
            });
          }
          sock.pipe(up).pipe(sock);
        });
        await new Promise<void>((resolve, reject) => {
          relay.once("error", reject);
          relay.listen(bind.port, bind.host, () => resolve());
        });
        try {
          const port = (relay.address() as AddressInfo).port;
          const host = bind.host.includes(":") ? `[${bind.host}]` : bind.host;
          await publish(c.public_url ?? `http://${host}:${port}`);
          await new Promise<void>((resolve) => {
            if (ctx.signal.aborted) return resolve();
            ctx.signal.addEventListener("abort", () => resolve(), {
              once: true,
            });
          });
        } finally {
          for (const s of sockets) s.destroy();
          await new Promise<void>((resolve) => relay.close(() => resolve()));
        }
      },
    });
}

/**
 * The fence's helper: starts argv with only the environment variables keep
 * names, in the directory the wrapper runs it in, passing on the signals
 * an interrupt sends, and exits as the command does.
 */
export function fence(keep: string[], argv: string[]): Promise<number> {
  const env: Record<string, string> = {};
  for (const name of keep) {
    const v = process.env[name];
    if (v !== undefined) env[name] = v;
  }
  return new Promise((resolve) => {
    const child = spawn(argv[0]!, argv.slice(1), { env, stdio: "inherit" });
    for (const sig of ["SIGTERM", "SIGINT", "SIGHUP"] as const)
      process.on(sig, () => child.kill(sig));
    child.on("error", (err) => {
      process.stderr.write(`yard-extension fence: ${err.message}\n`);
      resolve(127);
    });
    child.on("exit", (code, signal) =>
      resolve(code ?? (signal === null ? 1 : 128 + 15)),
    );
  });
}
