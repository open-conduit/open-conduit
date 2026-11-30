// Where an execution's segments live, shared by the executor and its jobs.
//
//   <state>/runs/<execution>/<segment>/
//     job.json     what the job runs: its steps, the step it starts at, its inputs and toolbelt
//     meta.json    the lease epoch it runs at and the job's process ID
//     ready        written once the job can take input
//     finish       written by whoever releases a held job
//     inbox/       injected Events, one file each
//     inputs.json  the Events the job read: its inputs, then the injected ones it took in
//     output.log   what its commands wrote
//     parked.json  the step to carry on from, when a call parked the run
//     result.json  the segment's result, as executor.wait answers it
//
// The execution's directory name is its ID, URI-encoded, so a sweep reads
// the ID back from the name. Each segment is one detached job: the first
// is the run, and each resume after a parked call starts the next.

import { mkdir, readFile, rename, writeFile } from "node:fs/promises";
import { join } from "node:path";

export const RecoverySchema = "steps.run.v1";

/** The continuity state an execution's segment is recovered from. */
export interface Recovery {
  execution: string;
  segment: number;
}

export interface Meta {
  epoch: number;
  pid: number;
}

/** A step: a command to run, or a toolbelt operation to call with input as its data. */
export interface Step {
  run?: string[];
  call?: string;
  input?: unknown;
}

export interface JobSpec {
  execution: string;
  segment: number;
  /** The index of the first step this segment runs. */
  from: number;
  steps: Step[];
  /** Wait for the finish file before running anything. */
  hold: boolean;
  /** The trigger and the inputs the segment was started with. */
  inputs: unknown[];
  env: Record<string, string>;
  /** Where the commands run: the binding's workspace or its dir (default the segment's directory). */
  dir?: string;
  toolbelt?: { endpoint: string; token?: string; tokenFile?: string };
}

export function runsDir(state: string): string {
  return join(state, "runs");
}

export function executionDir(state: string, execution: string): string {
  return join(runsDir(state), encodeURIComponent(execution));
}

export function segmentDir(
  state: string,
  execution: string,
  segment: number,
): string {
  return join(executionDir(state, execution), String(segment));
}

/** The execution a runs/ entry names, or undefined when the name is none this executor wrote. */
export function executionOf(name: string): string | undefined {
  try {
    const id = decodeURIComponent(name);
    return id !== "" && encodeURIComponent(id) === name ? id : undefined;
  } catch {
    return undefined;
  }
}

/** Writes v as JSON, whole or not at all. */
export async function writeJSON(path: string, v: unknown): Promise<void> {
  const tmp = `${path}.tmp`;
  await writeFile(tmp, JSON.stringify(v), { mode: 0o600 });
  await rename(tmp, path);
}

export async function readJSON<T>(path: string): Promise<T | undefined> {
  try {
    return JSON.parse(await readFile(path, "utf8")) as T;
  } catch {
    return undefined;
  }
}

export async function ensureDir(path: string): Promise<void> {
  await mkdir(path, { recursive: true, mode: 0o700 });
}

/** Whether a process of that ID runs. */
export function alive(pid: number | undefined): boolean {
  if (!pid || pid <= 0) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return (err as NodeJS.ErrnoException).code === "EPERM";
  }
}

export function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason);
    const t = setTimeout(() => {
      signal?.removeEventListener("abort", abort);
      resolve();
    }, ms);
    const abort = () => {
      clearTimeout(t);
      reject(signal!.reason);
    };
    signal?.addEventListener("abort", abort, { once: true });
  });
}
