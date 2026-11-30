// farm is a container provider that places each run on one of a pool of
// machines and relays the run's toolbelt back to the host over the
// forward's mutual TLS. The machines are fakes: directories under the
// type's state directory standing in for other machines, so the example
// runs anywhere Node does. What a real provider on real machines does at
// each step is said beside it.
//
// A binding's container config names the pool:
//
//   { "image": "…@sha256:…", "write": ["{workspace}"],
//     "provider": { "machines": ["m1", "m2"], "forward": "10.0.0.5" } }
//
// forward is the address on the host's network the machines reach it at;
// left out, runs reach the toolbelt's socket itself.

import { spawn } from "node:child_process";
import { randomBytes } from "node:crypto";
import {
  mkdir,
  readFile,
  readdir,
  rename,
  rm,
  writeFile,
} from "node:fs/promises";
import { join } from "node:path";
import {
  Code,
  ConfigError,
  ContainerLabel,
  type ContainerContext,
  type ContainerStatus,
  ProtocolError,
  extension,
  forwardAddress,
  t,
} from "@open-conduit/sdk";

export const Type = "farm";

const machineName = /^[a-z][a-z0-9-]{0,30}$/;
const containerID = /^([a-z][a-z0-9-]{0,30})\/([0-9a-f]{16})$/;

export const settings = t.object({
  machines: t.array(t.string({ description: "The pool's machines, by name." })),
  forward: t.optional(
    t.string({
      description:
        "The host's address on the machines' network: a loopback or private IP.",
    }),
  ),
});

/** What create records of a container on its machine, and the run helper reads. */
export interface Box {
  id: string;
  machine: string;
  image: string;
  labels: Record<string, string>;
  launch: { argv: string[]; dir: string; env: string[] };
  /** The run's toolbelt socket on the host, whose port file the relay reads. */
  toolbelt: string;
  /** The forward's address, when the run reaches the toolbelt through it. */
  forward: string;
  pid?: number;
  startedAt?: string;
  exitCode?: number;
}

/** The type's state directory: the farm's machines live under it. */
function root(ctx: ContainerContext): string {
  if (ctx.dir === "")
    throw new ProtocolError(
      Code.SandboxUnavailable,
      "farm: the host named no container directory",
    );
  return ctx.dir;
}

const machineDir = (ctx: ContainerContext, machine: string) =>
  join(root(ctx), "machines", machine);
const recordFile = (ctx: ContainerContext, id: string) => {
  const [, machine, n] = containerID.exec(id)!;
  return join(machineDir(ctx, machine!), "containers", `${n}.json`);
};

async function read(
  ctx: ContainerContext,
  id: string,
): Promise<Box | undefined> {
  if (!containerID.test(id)) return undefined;
  try {
    return JSON.parse(await readFile(recordFile(ctx, id), "utf8")) as Box;
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === "ENOENT") return undefined;
    // Anything else is the machine not answering: never "gone".
    throw err;
  }
}

/** Writes a record whole, so a reader never sees half of one. */
export async function write(file: string, r: Box): Promise<void> {
  const tmp = `${file}.${randomBytes(4).toString("hex")}`;
  await writeFile(tmp, JSON.stringify(r), { mode: 0o600 });
  await rename(tmp, file);
}

function alive(pid: number | undefined): boolean {
  if (pid === undefined) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch {
    return false;
  }
}

function status(r: Box): ContainerStatus {
  // A run whose helper went without recording an exit has ended.
  const running =
    r.startedAt !== undefined && r.exitCode === undefined && alive(r.pid);
  return {
    ref: { id: r.id, labels: r.labels },
    daemon: `farm:${r.machine}`,
    image: r.image,
    running,
    exit_code: r.exitCode ?? (r.startedAt !== undefined && !running ? -1 : 0),
    ...(r.startedAt ? { started_at: r.startedAt } : {}),
  };
}

/** Whether path is root or under it. */
const under = (path: string, root: string) =>
  path === root || path.startsWith(root.endsWith("/") ? root : `${root}/`);

export interface Options {
  /** The run helper's command, to which "run <record>" is appended. */
  helper: string[];
  /** The negative control: the helper relays in cleartext when mutual TLS fails. */
  cleartext?: boolean;
  command?: string[];
}

export function build(o: Options) {
  return extension("farm", {
    version: "0.1.0",
    title: "Farm",
    summary:
      "Runs each launch on one of a pool of machines (faked as directories) and relays its toolbelt over the forward's mutual TLS.",
    ...(o.command ? { command: o.command } : {}),
  }).containerProvider(Type, {
    settings,
    validate: ({ provider }) => {
      if (provider.machines.length === 0)
        throw new ConfigError(
          "/provider/machines",
          "empty",
          "name at least one machine",
        );
      provider.machines.forEach((m, i) => {
        if (!machineName.test(m))
          throw new ConfigError(
            `/provider/machines/${i}`,
            "invalid",
            "a machine name is lower-case letters, digits and hyphens",
          );
      });
      // The host checks the address too, before it listens there.
      if (provider.forward !== undefined)
        try {
          forwardAddress(provider.forward);
        } catch {
          throw new ConfigError(
            "/provider/forward",
            "invalid",
            "the forward is a literal loopback or private IP address",
          );
        }
    },

    // Plan applies the grant: every write the launch needs must be one the
    // binding grants (or the run's own directory). It never widens it.
    plan: ({ config, paths, needs, launch, placement }) => {
      const expand = (p: string) =>
        p
          .replace(/^\{workspace\}/, paths.workspace ?? "")
          .replace(/^\{run\}/, paths.run ?? "");
      const grants = [
        ...(config.write ?? []).map(expand),
        paths.run ?? "",
      ].filter((g) => g !== "");
      for (const w of needs.write ?? [])
        if (!grants.some((g) => under(w, g)))
          throw new ProtocolError(
            Code.SandboxDenied,
            `farm: write ${w} is outside the binding's grant`,
          );
      const machine = placement || config.provider.machines[0]!;
      if (!config.provider.machines.includes(machine))
        throw new ProtocolError(
          Code.SandboxUnavailable,
          `farm: ${machine} is not one of the binding's machines`,
        );
      return {
        image: config.image,
        summary: `on ${machine}, writing ${grants.join(", ")}`,
        data: {
          schema: "farm.plan.v1",
          data: {
            machine,
            write: grants,
            argv: launch.argv ?? [],
            dir: launch.dir ?? "",
            env: launch.env ?? [],
            toolbelt: paths.toolbelt ?? "",
            forward: config.provider.forward ?? "",
          },
        },
      };
    },

    // Create records the container on its machine, not started. A real
    // provider asks the machine's container runtime to create it. The
    // wrapper's argv is the run helper, which starts it attached.
    create: async ({ plan, labels }, ctx) => {
      const d = plan.data.data as {
        machine: string;
        argv: string[];
        dir: string;
        env: string[];
        toolbelt: string;
        forward: string;
      };
      const id = `${d.machine}/${randomBytes(8).toString("hex")}`;
      const file = recordFile(ctx, id);
      await mkdir(join(machineDir(ctx, d.machine), "containers"), {
        recursive: true,
        mode: 0o700,
      });
      await write(file, {
        id,
        machine: d.machine,
        image: plan.image,
        labels,
        launch: { argv: d.argv, dir: d.dir, env: d.env },
        toolbelt: d.toolbelt,
        forward: d.forward,
      });
      return {
        ref: { id, labels },
        daemon: `farm:${d.machine}`,
        argv: [...o.helper, "run", file, ...(o.cleartext ? ["cleartext"] : [])],
      };
    },

    signal: async (ref, signal, ctx) => {
      const r = await read(ctx, ref.id);
      if (r && alive(r.pid)) process.kill(r.pid!, signal as NodeJS.Signals);
    },

    stop: async (ref, graceMs, ctx) => {
      const r = await read(ctx, ref.id);
      if (!r || !alive(r.pid) || r.exitCode !== undefined) return;
      process.kill(r.pid!, "SIGTERM");
      const until = Date.now() + graceMs;
      while (alive(r.pid) && Date.now() < until)
        await new Promise((resolve) => setTimeout(resolve, 20));
      if (alive(r.pid)) process.kill(r.pid!, "SIGKILL");
    },

    inspect: async (ref, ctx) => {
      const r = await read(ctx, ref.id);
      if (r) return status(r);
      const machine = containerID.exec(ref.id)?.[1] ?? "";
      return { ref: { id: ref.id }, daemon: `farm:${machine}`, gone: true };
    },

    // Every machine's containers that carry the host's label, or a label
    // it had before; the host keeps only the owner's.
    list: async (owner, ctx) => {
      const hosts = new Set([ctx.hostLabel, ...ctx.formerHosts]);
      const out: ContainerStatus[] = [];
      let machines: string[] = [];
      try {
        machines = await readdir(join(root(ctx), "machines"));
      } catch (err) {
        if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err;
      }
      for (const m of machines) {
        let files: string[] = [];
        try {
          files = await readdir(join(machineDir(ctx, m), "containers"));
        } catch (err) {
          if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err;
        }
        for (const f of files.filter((f) => f.endsWith(".json"))) {
          const r = await read(ctx, `${m}/${f.slice(0, -5)}`);
          if (
            r &&
            hosts.has(r.labels[ContainerLabel.Host] ?? "") &&
            (owner.execution_id === "" ||
              r.labels[ContainerLabel.Execution] === owner.execution_id)
          )
            out.push(status(r));
        }
      }
      return out;
    },

    remove: async (ref, ctx) => {
      const r = await read(ctx, ref.id);
      if (!r) return;
      if (alive(r.pid) && r.exitCode === undefined)
        process.kill(r.pid!, "SIGKILL");
      await rm(recordFile(ctx, ref.id), { force: true });
    },

    forward: ({ provider }) => provider.forward ?? "",

    // The machine the Work last ran on, so its workspace there is reused,
    // or else the one with the fewest runs.
    place: async ({ config, prefer }, ctx) => {
      const machines = config.provider.machines;
      let id = machines.includes(prefer) ? prefer : "";
      if (id === "") {
        let fewest = Infinity;
        for (const m of machines) {
          let n = 0;
          try {
            n = (await readdir(join(machineDir(ctx, m), "containers"))).length;
          } catch {
            // A machine with nothing on it yet.
          }
          if (n < fewest) [id, fewest] = [m, n];
        }
      }
      await mkdir(join(machineDir(ctx, id), "site"), { recursive: true });
      return { id, daemon: `farm:${id}`, summary: `machine ${id}` };
    },

    // A command at a placement runs in the machine's own filesystem: its
    // directory is the command's, under the machine. A real provider runs
    // it there over its own channel (ssh, an agent).
    siteRun: async (placement, c, ctx) => {
      if (!machineName.test(placement))
        throw new ProtocolError(Code.SiteUnavailable, "farm: no such machine");
      const site = join(machineDir(ctx, placement), "site");
      try {
        await readdir(site);
      } catch {
        throw new ProtocolError(Code.SiteUnavailable, "farm: no such machine");
      }
      const cwd = join(site, c.dir || "/");
      await mkdir(cwd, { recursive: true });
      const limit = 1 << 20;
      return new Promise((resolve, reject) => {
        const p = spawn(c.argv[0]!, c.argv.slice(1), {
          cwd,
          env: Object.fromEntries(
            c.env.map((e) => {
              const at = e.indexOf("=");
              return [e.slice(0, at), e.slice(at + 1)];
            }),
          ),
          ...(c.timeoutMs > 0 ? { timeout: c.timeoutMs } : {}),
        });
        const out: Buffer[] = [];
        const err: Buffer[] = [];
        let size = 0;
        let truncated = false;
        const keep = (into: Buffer[]) => (d: Buffer) => {
          if (size + d.length > limit) {
            truncated = true;
            d = d.subarray(0, Math.max(0, limit - size));
          }
          size += d.length;
          into.push(d);
        };
        p.stdout.on("data", keep(out));
        p.stderr.on("data", keep(err));
        p.on("error", () =>
          reject(
            new ProtocolError(
              Code.SiteUnavailable,
              "farm: the command didn't start",
            ),
          ),
        );
        p.on("close", (code, signal) =>
          resolve({
            exitCode: code ?? (signal ? 128 : -1),
            stdout: Buffer.concat(out),
            stderr: Buffer.concat(err),
            truncated,
          }),
        );
        p.stdin.on("error", () => undefined);
        p.stdin.end(c.stdin);
      });
    },
  });
}
