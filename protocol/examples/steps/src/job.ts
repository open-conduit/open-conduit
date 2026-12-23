// One segment of an attempt, run as a detached process
// (steps-extension job <segment dir>) so it outlives the extension and the
// daemon: a restarted extension adopts it from its directory, never by
// reattaching to the process that started it.
//
// It waits for the finish file when held, takes in the Events injected so
// far, then runs its steps from where the segment starts. A command that
// fails fails the attempt. A toolbelt call whose result parks the run ends
// the turn there: the job records the next step, makes no further call and
// ends waiting, and a resume starts a new segment from that step. SIGINT
// (the executor's interrupt) ends it failed.

import { spawn, type ChildProcess } from "node:child_process";
import { appendFile, readdir, stat } from "node:fs/promises";
import { join } from "node:path";
import {
  type ExecutorResult,
  Toolbelt,
  ToolbeltError,
  TurnEnded,
  wireResult,
} from "@open-conduit/sdk";
import { type JobSpec, readJSON, sleep, writeJSON } from "./layout.ts";

/** How the job reaches the toolbelt; keepCalling is the negative control that ignores a parked result. */
export interface JobOptions {
  keepCalling?: boolean;
}

export async function job(dir: string, o: JobOptions = {}): Promise<void> {
  const spec = await readJSON<JobSpec>(join(dir, "job.json"));
  if (spec === undefined) throw new Error(`no job in ${dir}`);
  let interrupted = false;
  let child: ChildProcess | undefined;
  process.on("SIGINT", () => {
    interrupted = true;
    child?.kill("SIGKILL");
  });
  const finish = (r: ExecutorResult) =>
    writeJSON(join(dir, "result.json"), wireResult(r));
  const stopped = () =>
    finish({ outcome: { kind: "failed", summary: "interrupted" } });
  await writeJSON(join(dir, "ready"), process.pid);

  while (spec.hold && !interrupted) {
    if (await exists(join(dir, "finish"))) break;
    // Forgotten or swept while held: nothing is left to report to.
    if (!(await exists(join(dir, "job.json")))) return;
    await sleep(10);
  }
  if (interrupted) return stopped();

  // What was injected before now is taken in; anything later stays
  // pending, and the host presents it again.
  const injected: { id: string }[] = [];
  for (const name of (await readdir(join(dir, "inbox"))).sort()) {
    if (!name.endsWith(".json")) continue;
    const e = await readJSON<{ id: string }>(join(dir, "inbox", name));
    if (e?.id) injected.push(e);
  }
  const consumed = [...new Set(injected.map((e) => e.id))].sort();
  const readAt = new Date().toISOString();
  const inputs = join(dir, "inputs.json");
  await writeJSON(inputs, [...spec.inputs, ...injected]);

  const t = spec.toolbelt;
  const connect = () =>
    t === undefined
      ? undefined
      : new Toolbelt({
          endpoint: t.endpoint,
          ...(t.token ? { token: t.token } : {}),
          ...(t.tokenFile ? { tokenFile: t.tokenFile } : {}),
        });
  const belt = connect();
  let commands = 0;
  const done = (r: ExecutorResult) =>
    finish({
      ...r,
      usage: {
        ...(commands > 0 ? { units: { commands } } : {}),
        attribution: { executor: "steps" },
      },
      ...(consumed.length > 0
        ? {
            consumedInputs: consumed,
            consumedAt: Object.fromEntries(consumed.map((id) => [id, readAt])),
          }
        : {}),
    });

  for (let i = spec.from; i < spec.steps.length; i++) {
    if (interrupted) return stopped();
    const step = spec.steps[i]!;
    if (step.run) {
      commands++;
      const code = await run(
        step.run,
        spec.dir ?? dir,
        dir,
        {
          ...spec.env,
          STEPS_INPUTS: inputs,
        },
        (c) => (child = c),
      );
      child = undefined;
      if (interrupted) return stopped();
      if (code !== 0)
        return done({
          outcome: {
            kind: "failed",
            summary: `step ${i + 1}: ${step.run[0]} exited ${code}`,
          },
        });
      continue;
    }
    const op = step.call!;
    const b = o.keepCalling ? connect() : belt;
    if (b === undefined)
      return done({
        outcome: {
          kind: "failed",
          summary: `step ${i + 1}: the binding gives no toolbelt to call ${op}`,
        },
        permanent: true,
      });
    try {
      // The request ID makes a segment that runs again (an adopted job
      // restarted) replay the call rather than make it twice.
      await b.operation(op, step.input ?? {}, {
        requestId: `${spec.execution}/${spec.segment}/${i}`,
      });
    } catch (err) {
      if (err instanceof TurnEnded) break;
      const why =
        err instanceof ToolbeltError
          ? `${err.code}: ${err.message}`
          : String(err);
      return done({
        outcome: { kind: "failed", summary: `step ${i + 1}: ${op}: ${why}` },
      });
    }
    if (b.ended !== undefined && !o.keepCalling) {
      // The call parked the run: the host has released its authority, so
      // the turn ends here and a resume carries on from the next step.
      await writeJSON(join(dir, "parked.json"), { next: i + 1 });
      return done({
        outcome: {
          kind: "waiting",
          summary: b.ended.summary || `waiting after ${op}`,
        },
      });
    }
  }
  return done({
    outcome: { kind: "completed", summary: `ran ${spec.steps.length} steps` },
  });
}

async function exists(path: string): Promise<boolean> {
  try {
    await stat(path);
    return true;
  } catch {
    return false;
  }
}

/** Runs argv in cwd with only env, its output appended to dir's output.log, and resolves its exit code. */
function run(
  argv: string[],
  cwd: string,
  dir: string,
  env: Record<string, string>,
  started: (c: ChildProcess) => void,
): Promise<number> {
  return new Promise((resolve) => {
    const log = join(dir, "output.log");
    const c = spawn(argv[0]!, argv.slice(1), {
      cwd,
      env,
      stdio: ["ignore", "pipe", "pipe"],
    });
    started(c);
    const write = (chunk: Buffer) => void appendFile(log, chunk);
    c.stdout!.on("data", write);
    c.stderr!.on("data", write);
    c.on("error", () => resolve(127));
    c.on("close", (code, signal) => resolve(code ?? (signal ? 128 : 1)));
  });
}
