// Configuration candidates (config.candidate) and setup flows (setup.run),
// as protocol/sdk serves sdk.Extension's ConfigCandidate and Setups
// (protocol/sdk/sdk.go and surfaces.go). Core owns the review and the
// apply: an extension's Work proposes, the operator decides through the
// extension's own actions, and only the operator applies. A setup flow
// runs at CLI time (`open-conduit init <type>`), driving the operator
// through the host's setup.* callbacks.

import { Code, ProtocolError } from "./errors.ts";
import type { Context } from "./extension.ts";
import type { Host } from "./host.ts";
import { t } from "./schema.ts";
import {
  type CandidateChange as WireChange,
  type CandidateEdit,
  type ConfigCandidateResult,
  SetupAnswer,
  type SetupFlag,
  type SetupRunParams,
  type SetupRunResult,
  type Work,
} from "./wire.ts";

/** The change states core knows (extension.ChangeProposed, ChangeApproved); others (rejected, withdrawn, applied) are shown as they are. */
export const ChangeState = {
  /** Waiting on the operator. */
  Proposed: "proposed",
  /** Approved and waiting to be applied. */
  Approved: "approved",
} as const;

export type { CandidateEdit };

interface ChangeBase {
  id: string;
  state: string;
  /** What the change does, in the operator's words. */
  title?: string;
  why?: string;
  problems?: string[];
  approve?: string;
  reject?: string;
}

/**
 * One proposed change (extension.CandidateChange): an edit at a JSON
 * pointer of the config file, with its reason, the redacted value before
 * and after (undefined when there is none: an add, a remove) and its
 * problems. approve and reject are the IDs of the extension's actions that
 * decide it, when offered now; reject takes an optional reason as input.
 */
export interface CandidateChange extends ChangeBase {
  op: string;
  pointer: string;
  before?: unknown;
  after?: unknown;
  edits?: undefined;
}

/**
 * A change of several edits, decided as a whole (extension.CandidateChange
 * with Edits). It needs configCandidate's edits option.
 */
export interface GroupedChange extends ChangeBase {
  edits: CandidateEdit[];
  op?: undefined;
  pointer?: undefined;
  before?: undefined;
  after?: undefined;
}

/**
 * The configuration a Work proposes (extension.Candidate). handle is one
 * the host gave the extension (host.configBase, host.configEdit) on the
 * config file text with every approved change made, baseGeneration the
 * generation it is based on and hash its hash (host.configValidate). The
 * host serves the text behind it to the operator alone, who applies it;
 * nothing else can. Leave handle out while nothing is approved: there is
 * nothing to apply yet. approveAll and validate are the IDs of the actions
 * that approve every open change and validate the approved ones, when
 * offered now.
 */
export interface Candidate {
  handle?: string;
  baseGeneration?: string;
  hash?: string;
  /** Every change proposed on the Work, in proposal order. */
  changes?: (CandidateChange | GroupedChange)[];
  approveAll?: string;
  validate?: string;
}

/**
 * Says what a Work proposes (extension.ConfigCandidate, manifest
 * config_candidate): undefined for a Work with nothing proposed. The host
 * asks only an extension with the config.read permission, which
 * registering one asks for, about Work of a kind it owns, and bounds the
 * call to five seconds, asking again after a KV conflict.
 */
export type ConfigCandidateFn = (
  work: Work,
  ctx: Context,
) => Candidate | undefined | Promise<Candidate | undefined>;

/** c on the wire (protocol.FromCandidate); undefined is a Work with nothing proposed. */
export function candidateResult(
  c: Candidate | undefined,
): ConfigCandidateResult {
  if (c === undefined) return { found: false };
  const out: ConfigCandidateResult = { found: true };
  if (c.handle) out.handle = c.handle;
  if (c.baseGeneration) out.base_generation = c.baseGeneration;
  if (c.hash) out.hash = c.hash;
  if (c.changes !== undefined && c.changes.length > 0)
    out.changes = c.changes.map(wireChange);
  if (c.approveAll) out.approve_all = c.approveAll;
  if (c.validate) out.validate = c.validate;
  return out;
}

function wireChange(c: CandidateChange | GroupedChange): WireChange {
  return {
    id: c.id,
    op: c.op ?? "",
    pointer: c.pointer ?? "",
    state: c.state,
    ...(c.title ? { title: c.title } : {}),
    ...(c.why ? { why: c.why } : {}),
    ...(c.before === undefined ? {} : { before: c.before }),
    ...(c.after === undefined ? {} : { after: c.after }),
    ...(c.edits === undefined ? {} : { edits: [...c.edits] }),
    ...(c.problems !== undefined && c.problems.length > 0
      ? { problems: [...c.problems] }
      : {}),
    ...(c.approve ? { approve: c.approve } : {}),
    ...(c.reject ? { reject: c.reject } : {}),
  };
}

/** The candidate a config.candidate answer carries (ConfigCandidateResult.Candidate), or undefined when it has none. */
export function candidateOf(r: ConfigCandidateResult): Candidate | undefined {
  if (!r.found) return undefined;
  return {
    ...(r.handle ? { handle: r.handle } : {}),
    ...(r.base_generation ? { baseGeneration: r.base_generation } : {}),
    ...(r.hash ? { hash: r.hash } : {}),
    ...(r.changes !== undefined && r.changes.length > 0
      ? {
          changes: r.changes.map((c) => ({
            id: c.id,
            state: c.state,
            ...(c.title ? { title: c.title } : {}),
            ...(c.why ? { why: c.why } : {}),
            ...(c.edits !== undefined && c.edits.length > 0
              ? { edits: [...c.edits] }
              : {
                  op: c.op,
                  pointer: c.pointer,
                  ...(c.before === undefined ? {} : { before: c.before }),
                  ...(c.after === undefined ? {} : { after: c.after }),
                }),
            ...(c.problems ? { problems: [...c.problems] } : {}),
            ...(c.approve ? { approve: c.approve } : {}),
            ...(c.reject ? { reject: c.reject } : {}),
          })),
        }
      : {}),
    ...(r.approve_all ? { approveAll: r.approve_all } : {}),
    ...(r.validate ? { validate: r.validate } : {}),
  };
}

/**
 * Thrown by a SetupHost's prompt or choose when the session takes no
 * interactive input (extension.ErrSetupNoInput): a flow run with flags
 * alone, say. Fall back to a default or ask for a flag.
 */
export class SetupNoInput extends Error {
  constructor(message = "setup: no interactive input") {
    super(message);
    this.name = "SetupNoInput";
  }
}

/**
 * A setup flow's usage error (extension.ErrSetupUsage): the arguments it
 * was given don't make sense. It crosses as invalid with its message,
 * which the operator reads with the flow's usage, so it must be fixed text
 * with no secret in it.
 */
export class SetupUsageError extends ProtocolError {
  constructor(message: string) {
    super(Code.Invalid, message);
    this.name = "SetupUsageError";
  }
}

/**
 * What a setup flow drives the operator through (extension.SetupHost),
 * each call one of the host's setup.* callbacks for this run. The host
 * answers them only while the run lasts.
 */
export interface SetupHost {
  /** The existing config document, when there is one, so a flow can reuse connections or pick a free scope ID. */
  readonly config: Uint8Array | undefined;
  /** The operator's working directory. */
  readonly cwd: string;
  /** Open Conduit's private state directory, for files a flow must prepare. */
  readonly stateDir: string;
  /** `--dry-run`: no secrets are stored and nothing is saved. */
  readonly dryRun: boolean;
  /** Shows the operator a line of text. A failure to show it is ignored, as the Go SDK ignores it. */
  print(text: string): Promise<void>;
  /** Asks a question, answering default when the operator just presses enter; secret hides what they type. Throws SetupNoInput without interactive input. */
  prompt(
    question: string,
    o?: { default?: string; secret?: boolean },
  ): Promise<string>;
  /** Asks the operator to choose one of options, answering its index. Throws SetupNoInput without interactive input. */
  choose(question: string, options: string[]): Promise<number>;
  /** Opens a URL in the operator's browser, or shows it. */
  openURL(url: string): Promise<void>;
  /** Stores a secret through the host's secret store (keyring, else the owner-only secrets file) and answers its reference, such as "keyring:bot-token", for the config to name rather than the value. In a dry run it stores nothing and answers the reference it would use. */
  storeSecret(name: string, value: string): Promise<string>;
  /** Finds a program on the operator's PATH: its path, or undefined. */
  lookPath(name: string): Promise<string | undefined>;
  /** Runs a command attached to the operator's terminal in dir. */
  run(
    dir: string,
    name: string,
    args?: string[],
    signal?: AbortSignal,
  ): Promise<void>;
}

/**
 * What a setup flow found (extension.SetupResult), which the host merges
 * into the config: each connection is added when none with its id exists
 * (an existing one is kept), and the scope replaces one with the same id
 * only with --force. summary lines are printed once the config is saved,
 * and next lists follow-up commands.
 */
export interface SetupResult {
  connections?: unknown[];
  scope?: unknown;
  summary?: string[];
  next?: string[];
}

/**
 * An `open-conduit init <type>` flow (extension.Setup, manifest setup).
 * type is the setup type, summary what `init` lists, usage its flags in
 * one line and flags what each of them does, for `init <type> --help`, and
 * firstRun marks the setup whose result, with no flags, is the
 * configuration a daemon with no config file and no stored generation
 * runs on. run gets the flow's arguments and the SetupHost of the run.
 * Throw SetupUsageError for arguments that don't make sense. A
 * SetupNoInput (a question the host can't ask, an open or a command it
 * can't run) crosses as unsupported with its message, which the operator
 * reads, so it must be fixed text with no secret in it. Any other
 * ProtocolError crosses with its code and message, and anything else
 * thrown as a fixed internal error.
 */
export interface SetupSpec {
  type: string;
  summary: string;
  usage?: string;
  flags?: SetupFlag[];
  firstRun?: boolean;
  /**
   * Marks a setup that needs no service and no answers, which
   * `open-conduit try` runs to show one agent at work. Given `--dir DIR`
   * alone, its result has no connection, and the first binding of its scope
   * does a task a person gives it by hand in the folder DIR. Its summary
   * says what the agent may do there, because the host shows that before it
   * starts the agent.
   */
  trial?: boolean;
  run: (
    args: string[],
    host: SetupHost,
    ctx: Context,
  ) => SetupResult | Promise<SetupResult>;
}

const Empty = t.object({}, { open: true });

/** The SetupHost over the setup.* callbacks of run p. */
export function setupHost(
  host: Host,
  p: SetupRunParams,
  signal: AbortSignal,
): SetupHost {
  const run = p.run;
  // A host with no operator to ask, open for or run for answers
  // unsupported, which the flow sees as SetupNoInput.
  const noInput = (err: unknown): never => {
    if (err instanceof ProtocolError && err.code === Code.Unsupported)
      throw new SetupNoInput();
    throw err;
  };
  const ask = async (
    method: string,
    params: Record<string, unknown>,
  ): Promise<SetupAnswer> => {
    try {
      return await host.call(method, { run, ...params }, SetupAnswer, signal);
    } catch (err) {
      return noInput(err);
    }
  };
  return {
    config:
      p.config === undefined || p.config === ""
        ? undefined
        : new Uint8Array(Buffer.from(p.config, "base64")),
    cwd: p.cwd,
    stateDir: p.state_dir,
    dryRun: p.dry_run === true,
    async print(text) {
      try {
        await host.call("setup.print", { run, text }, Empty, signal);
      } catch {
        // As the Go SDK's Printf: showing a line never fails the flow.
      }
    },
    async prompt(question, o = {}) {
      const out = await ask("setup.prompt", {
        question,
        ...(o.default ? { default: o.default } : {}),
        ...(o.secret ? { secret: true } : {}),
      });
      return out.value ?? "";
    },
    async choose(question, options) {
      const out = await ask("setup.choose", { question, options });
      return out.index ?? 0;
    },
    async openURL(url) {
      await host
        .call("setup.open_url", { run, url }, Empty, signal)
        .catch(noInput);
    },
    async storeSecret(name, value) {
      const out = await host.call(
        "setup.store_secret",
        { run, name, value },
        SetupAnswer,
        signal,
      );
      return out.value ?? "";
    },
    async lookPath(name) {
      try {
        const out = await host.call(
          "setup.look_path",
          { run, name },
          SetupAnswer,
          signal,
        );
        return out.found ? (out.value ?? "") : undefined;
      } catch {
        // As the Go SDK's LookPath: a failed lookup finds nothing.
        return undefined;
      }
    },
    async run(dir, name, args = [], s = signal) {
      await host
        .call(
          "setup.run_command",
          { run, dir, name, ...(args.length > 0 ? { args } : {}) },
          Empty,
          s,
        )
        .catch(noInput);
    },
  };
}

/** r on the wire (protocol.SetupRunResult). */
export function setupResult(r: SetupResult): SetupRunResult {
  return {
    ...(r.connections !== undefined && r.connections.length > 0
      ? { connections: [...r.connections] }
      : {}),
    ...(r.scope === undefined ? {} : { scope: r.scope }),
    ...(r.summary !== undefined && r.summary.length > 0
      ? { summary: [...r.summary] }
      : {}),
    ...(r.next !== undefined && r.next.length > 0 ? { next: [...r.next] } : {}),
  };
}
