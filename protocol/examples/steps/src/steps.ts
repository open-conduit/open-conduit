// The steps executor: a binding's config is a list of steps, each a
// command to run or a toolbelt operation to call, and each attempt runs
// them in order as a detached job (job.ts). Nothing in it is an agent: it
// is the shape a shell script, a build or a deploy fits, under the same
// lifecycle as any executor.
//
// Capabilities: interrupt, inject and resume, and the toolbelt through the
// SDK. Controls: stop (epoch-fenced), forget and sweep. A binding with a
// resource runs its commands in the workspace it acquires, in the mode the
// config's workspace_mode names (resource_mode); one without runs them in
// its dir, which a binding from an included folder resolves against that
// folder (folder_config). The config's playbook is handed to the commands
// (playbook), and the first command's program is what doctor probes for
// where a binding runs (version_probe). The continuity
// state names the execution and its segment, so a restarted extension
// adopts the live job or its finished result through recover, and a call
// that parks the run ends the segment; resume starts the next segment from
// the step after it, with the wake's inputs.

import { spawn } from "node:child_process";
import { readdir, rm } from "node:fs/promises";
import { isAbsolute, join, resolve } from "node:path";
import {
  type AttemptRequest,
  Code,
  type ExecutorContext,
  ProtocolError,
  type RunHandle,
  type SweepReport,
  type Infer,
  extension,
  fromWireResult,
  t,
} from "@open-conduit/sdk";
import type { Event, Payload, Result } from "@open-conduit/sdk";
import {
  type JobSpec,
  type Meta,
  RecoverySchema,
  type Recovery,
  alive,
  ensureDir,
  executionDir,
  executionOf,
  readJSON,
  runsDir,
  segmentDir,
  sleep,
  writeJSON,
} from "./layout.ts";

export const Name = "steps";

const Step = t.object({
  run: t.optional(
    t.array(t.string(), { description: "A command and its arguments." }),
  ),
  call: t.optional(t.string({ description: "A toolbelt operation to call." })),
  input: t.optional(t.any({ description: "The call's input data." })),
});

export const Config = t.object({
  steps: t.array(Step, { description: "What each attempt does, in order." }),
  hold: t.optional(
    t.boolean({
      description:
        "Wait until the segment's finish file exists before running anything.",
    }),
  ),
  workspace_mode: t.optional(
    t.string({
      description:
        "The resource mode a binding with a resource acquires its workspace in; the resource config's default when unset.",
    }),
  ),
  dir: t.optional(
    t.string({
      description:
        "Where the commands run when the binding has no resource: an absolute path, or one relative to the included folder the binding comes from.",
    }),
  ),
  playbook: t.optional(
    t.string({
      description:
        "A playbook the commands read, through STEPS_PLAYBOOK (its SKILL.md under the host's playbook directory).",
    }),
  ),
});

type StepsConfig = Infer<typeof Config>;

/** The first command a config runs, which is what shows the binding can run where it does. */
function firstProgram(c: StepsConfig): string | undefined {
  return c.steps.find((s) => s.run !== undefined)?.run?.[0];
}

export interface Options {
  /** The command that runs one job; the segment directory is added. */
  job: string[];
  /** hoarding: the negative control whose sweep releases nothing. */
  mode?: "hoarding";
  /** The package's command (default ["steps-extension"]). */
  command?: string[];
}

function recovery(execution: string, segment: number): Payload {
  return { schema: RecoverySchema, data: { execution, segment } };
}

function parse(state: Payload, execution: string): Recovery | undefined {
  const d = state.data as Partial<Recovery> | undefined;
  if (
    state.schema !== RecoverySchema ||
    d?.execution !== execution ||
    !Number.isInteger(d.segment) ||
    d.segment! < 1
  )
    return undefined;
  return { execution, segment: d.segment! };
}

/** Observes a segment until its job writes a result. */
function handle(dir: string): RunHandle {
  return {
    wait: async (signal) => {
      let vanished = 0;
      for (;;) {
        const r = await readJSON<Result>(join(dir, "result.json"));
        if (r !== undefined) return fromWireResult(r);
        const m = await readJSON<Meta>(join(dir, "meta.json"));
        if (m !== undefined && !alive(m.pid) && ++vanished > 20)
          throw new Error("steps: the job exited without a result");
        await sleep(10, signal);
      }
    },
  };
}

/** The latest segment of an execution, and whether its job still runs. */
async function latest(
  state: string,
  execution: string,
): Promise<{ dir: string; meta: Meta; live: boolean } | undefined> {
  let segments: number[];
  try {
    segments = (await readdir(executionDir(state, execution)))
      .map(Number)
      .filter((n) => Number.isInteger(n) && n > 0);
  } catch {
    return undefined;
  }
  if (segments.length === 0) return undefined;
  const dir = segmentDir(state, execution, Math.max(...segments));
  const meta = await readJSON<Meta>(join(dir, "meta.json"));
  if (meta === undefined) return undefined;
  const done = (await readJSON(join(dir, "result.json"))) !== undefined;
  return { dir, meta, live: !done && alive(meta.pid) };
}

export function build(o: Options) {
  const launch = async (
    r: AttemptRequest<StepsConfig>,
    ctx: ExecutorContext,
    segment: number,
    from: number,
    workdir: string | undefined,
  ): Promise<RunHandle> => {
    const dir = segmentDir(ctx.stateDir, r.execution.id, segment);
    await ensureDir(join(dir, "inbox"));
    const c = r.context;
    const playbook =
      r.config.playbook && c.playbook_dir
        ? join(c.playbook_dir, "skills", r.config.playbook, "SKILL.md")
        : undefined;
    const spec: JobSpec = {
      execution: r.execution.id,
      segment,
      from,
      steps: r.config.steps,
      hold: r.config.hold === true,
      inputs: [r.trigger, ...r.inputs],
      // A sanitized baseline: PATH, then the scope's layer, then the
      // variables the binding passes from the host.
      env: {
        PATH: process.env.PATH ?? "/usr/bin:/bin",
        ...(c.env ?? {}),
        ...(c.host_env ?? {}),
        ...(playbook ? { STEPS_PLAYBOOK: playbook } : {}),
      },
      ...(workdir ? { dir: workdir } : {}),
      ...(c.toolbelt_endpoint && (c.toolbelt_token_file || c.toolbelt_token)
        ? {
            toolbelt: {
              endpoint: c.toolbelt_endpoint,
              // The host-kept file when there is one, which it rotates;
              // the token itself only when there isn't.
              ...(c.toolbelt_token_file
                ? { tokenFile: c.toolbelt_token_file }
                : { token: c.toolbelt_token! }),
            },
          }
        : {}),
    };
    await writeJSON(join(dir, "job.json"), spec);
    const job = spawn(o.job[0]!, [...o.job.slice(1), dir], {
      detached: true,
      stdio: "ignore",
    });
    job.unref();
    const pid = await new Promise<number>((resolve, reject) => {
      job.once("spawn", () => resolve(job.pid!));
      job.once("error", reject);
    });
    await writeJSON(join(dir, "meta.json"), {
      epoch: r.execution.lease.epoch,
      pid,
    });
    return handle(dir);
  };

  const adopt = async (
    r: AttemptRequest<unknown>,
    state: Payload,
    ctx: ExecutorContext,
  ): Promise<RunHandle> => {
    const s = parse(state, r.execution.id);
    if (s === undefined)
      throw new ProtocolError(Code.NotAdoptable, "not a steps run");
    const dir = segmentDir(ctx.stateDir, s.execution, s.segment);
    const meta = await readJSON<Meta>(join(dir, "meta.json"));
    const done = (await readJSON(join(dir, "result.json"))) !== undefined;
    if (meta === undefined || (!done && !alive(meta.pid)))
      throw new ProtocolError(Code.NotAdoptable, "nothing left to adopt");
    if (r.execution.lease.epoch > meta.epoch)
      await writeJSON(join(dir, "meta.json"), {
        ...meta,
        epoch: r.execution.lease.epoch,
      });
    // The identical state again, under the adopting lease.
    await r.persistRecovery(state);
    return handle(dir);
  };

  /** Where a run's commands go: its workspace when the binding has a resource, else its dir. */
  const workdir = async (
    r: AttemptRequest<StepsConfig>,
  ): Promise<string | undefined> => {
    if (r.resources === undefined) return r.config.dir;
    const res = await r.resources.acquire({
      ...(r.config.workspace_mode ? { mode: r.config.workspace_mode } : {}),
    });
    if (res.setupFailed)
      throw new ProtocolError(Code.Invalid, "the workspace's setup failed");
    return res.dir || undefined;
  };

  const ext = extension(Name, {
    version: "0.1.0",
    summary:
      "Example executor in TypeScript: runs a binding's commands and toolbelt calls in order as a detached job.",
    command: o.command ?? ["steps-extension"],
  }).executor(Name, {
    capabilities: {
      interrupt: true,
      inject: true,
      resume: true,
      toolbelt: "sdk",
    },
    config: Config,
    fields: [
      {
        name: "steps",
        help: "The commands ({run}) and toolbelt calls ({call, input}) each attempt makes, in order.",
        required: true,
      },
      {
        name: "hold",
        help: "Wait for the segment's finish file before running anything.",
      },
      {
        name: "workspace_mode",
        help: "The resource mode (shared, work or fresh) of the workspace a binding with a resource runs in.",
      },
      {
        name: "dir",
        help: "Where the commands run when the binding has no resource.",
      },
      {
        name: "playbook",
        help: "A playbook the commands read through STEPS_PLAYBOOK.",
      },
    ],
    resourceMode: (c) => c.workspace_mode ?? "",
    playbook: (c) => c.playbook ?? "",
    versionProbe: (c) => {
      const program = firstProgram(c);
      // Where it is on the binding's PATH: the first line doctor shows.
      return program === undefined
        ? undefined
        : { argv: ["sh", "-c", 'command -v -- "$0"', program] };
    },
    folderConfig: (c, folder, resource) => {
      const dir = typeof c.dir === "string" ? c.dir : undefined;
      if (dir !== undefined && dir !== "" && !isAbsolute(dir))
        return { ...c, dir: resolve(folder, dir) };
      // A binding without a resource runs in its folder by default.
      if (dir === undefined && !resource) return { ...c, dir: folder };
      return c;
    },
    validate: (c) => {
      if (c.dir !== undefined && !isAbsolute(c.dir))
        throw new Error("dir must be an absolute path");
      if (
        c.workspace_mode !== undefined &&
        !["shared", "work", "fresh"].includes(c.workspace_mode)
      )
        throw new Error("workspace_mode must be shared, work or fresh");
      c.steps.forEach((s, i) => {
        if ((s.run === undefined) === (s.call === undefined))
          throw new Error(`step ${i + 1} needs exactly one of run and call`);
        if (s.run !== undefined && s.run.length === 0)
          throw new Error(`step ${i + 1} runs no command`);
      });
    },
    run: async (r, ctx) => {
      // Saved before anything launches: a crash after it is adopted, or
      // found to have run nothing.
      await r.persistRecovery(recovery(r.execution.id, 1));
      return launch(r, ctx, 1, 0, await workdir(r));
    },
    recover: adopt,
    resume: async (r, state, ctx) => {
      const s = parse(state, r.execution.id);
      if (s === undefined)
        throw new ProtocolError(Code.NotAdoptable, "not a steps run");
      const parked = await readJSON<{ next: number }>(
        join(segmentDir(ctx.stateDir, s.execution, s.segment), "parked.json"),
      );
      if (parked === undefined)
        throw new ProtocolError(Code.NotAdoptable, "the run isn't parked");
      const next = s.segment + 1;
      // Acquiring again returns the run's own lease (the provider's
      // contract), so the next segment runs where the host vouches for.
      const dir = await workdir(r);
      await r.persistRecovery(recovery(r.execution.id, next));
      return launch(r, ctx, next, parked.next, dir);
    },
    inject: async (execution, event: Event, ctx) => {
      const l = await latest(ctx.stateDir, execution);
      if (l === undefined || !l.live)
        throw new ProtocolError(Code.NotAccepting, "no job of it runs here");
      const name = `${encodeURIComponent(event.id ?? "")}.json`;
      // Once per Event: a retried dispatch leaves the first copy.
      if ((await readJSON(join(l.dir, "inbox", name))) === undefined)
        await writeJSON(join(l.dir, "inbox", name), event);
    },
    takenIn: async (execution, ctx) => {
      const l = await latest(ctx.stateDir, execution);
      if (l === undefined) return [];
      return (await readJSON<string[]>(join(l.dir, "taken.json"))) ?? [];
    },
    interrupt: async (execution, ctx) => {
      const l = await latest(ctx.stateDir, execution);
      if (l === undefined || !l.live)
        throw new ProtocolError(Code.NotAccepting, "no job of it runs here");
      process.kill(l.meta.pid, "SIGINT");
    },
    stop: async (execution, epoch, ctx) => {
      const l = await latest(ctx.stateDir, execution);
      if (l === undefined) return;
      if (l.meta.epoch > epoch)
        throw new ProtocolError(
          Code.Conflict,
          `stop fenced: epoch ${epoch} adopted by ${l.meta.epoch}`,
        );
      if (alive(l.meta.pid))
        try {
          process.kill(-l.meta.pid, "SIGKILL");
        } catch {
          // Gone between the check and the signal.
        }
      while (alive(l.meta.pid)) await sleep(10, ctx.signal);
    },
    forget: async (execution, ctx) => {
      await rm(executionDir(ctx.stateDir, execution), {
        recursive: true,
        force: true,
      });
    },
    sweep: async (known, ctx): Promise<SweepReport> => {
      const report: Required<SweepReport> = { removed: [], kept: [] };
      let names: string[];
      try {
        names = await readdir(runsDir(ctx.stateDir));
      } catch {
        return report;
      }
      const ids = new Map<string, string>();
      for (const name of names) {
        const id = executionOf(name);
        if (id === undefined)
          report.kept.push({ ref: join("runs", name), kept: "unmapped" });
        else ids.set(id, name);
      }
      const held = await known([...ids.keys()]);
      if (o.mode === "hoarding") return report;
      for (const [id, name] of ids) {
        if (held.has(id)) continue;
        if ((await latest(ctx.stateDir, id))?.live) {
          report.kept.push({
            executionId: id,
            ref: join("runs", name),
            kept: "in_use",
          });
          continue;
        }
        try {
          await rm(executionDir(ctx.stateDir, id), {
            recursive: true,
            force: true,
          });
          report.removed.push(id);
        } catch {
          report.kept.push({
            executionId: id,
            ref: join("runs", name),
            kept: "remove_failed",
          });
        }
      }
      return report;
    },
  });
  return ext;
}
