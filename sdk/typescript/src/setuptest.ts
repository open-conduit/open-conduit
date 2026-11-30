// The test host's config service (config.*) and setup session (setup.*),
// as the host answers them: config text behind handles, every copy the
// extension sees redacted, and a setup run's callbacks answered from a
// script and recorded. Nothing here reads the operator's config, a
// terminal, PATH or a secret store.

import { createHash } from "node:crypto";
import { Code, ProtocolError } from "./errors.ts";
import { type Infer, type Type, matches } from "./schema.ts";
import {
  type ConfigBaseResult,
  type ConfigDiagnostic,
  ConfigEditParams,
  type ConfigEditResult,
  ConfigHandleParams,
  ConfigTraceParams,
  type ConfigTraceResult,
  type ConfigValidateResult,
  SetupChooseParams,
  SetupCommandParams,
  SetupLookPathParams,
  SetupPrintParams,
  SetupPromptParams,
  SetupSecretParams,
  SetupURLParams,
} from "./wire.ts";

/** The redacted stand-in for a secret reference, as the host writes it. */
export const Redacted = "[redacted]";

/**
 * The configuration the test host's config service holds (TestHostOptions.
 * config). text is the config file's text; validate answers a candidate's
 * diagnostics (default: none for a JSON object, one for anything else) and
 * trace a config.trace (default: the error "the test host traces no
 * samples").
 */
export interface TestConfig {
  text: string;
  /** The committed generation (default "1"). */
  generation?: string;
  /** The IDs of scopes from included folders. */
  folders?: string[];
  validate?: (text: string) => ConfigDiagnostic[];
  trace?: (
    text: string,
    scope: string,
    sample: string | undefined,
  ) => ConfigTraceResult;
}

function invalid(message: string): ProtocolError {
  return new ProtocolError(Code.Invalid, message);
}

function params<S extends Type<unknown>>(schema: S, raw: unknown): Infer<S> {
  const p = raw ?? {};
  if (!matches(schema, p)) throw invalid("malformed params");
  return p;
}

/** The hash the host gives config text: its SHA-256, hex. */
export function configHash(text: string): string {
  return createHash("sha256").update(text).digest("hex");
}

/** A JSON pointer's segments, unescaped (RFC 6901). */
function segments(pointer: string): string[] {
  return pointer
    .slice(1)
    .split("/")
    .map((s) => s.replaceAll("~1", "/").replaceAll("~0", "~"));
}

function redactRef(v: unknown): unknown {
  return v === false ? false : Redacted;
}

/** v with every secret_refs value redacted, as the host redacts config text. */
function redactValue(v: unknown, refs: boolean): unknown {
  if (Array.isArray(v)) return v.map((m) => redactValue(m, false));
  if (v !== null && typeof v === "object") {
    const out: Record<string, unknown> = {};
    for (const [k, m] of Object.entries(v))
      out[k] = refs ? redactRef(m) : redactValue(m, k === "secret_refs");
    return out;
  }
  return v;
}

/** A value found at pointer, redacted: the reference itself inside a secret_refs object, its values when pointer is one. */
function redactAt(pointer: string, v: unknown): unknown {
  if (v === undefined) return undefined;
  const parts = pointer.split("/");
  if (parts.length >= 3 && parts[parts.length - 2] === "secret_refs")
    return redactRef(v);
  return redactValue(v, parts[parts.length - 1] === "secret_refs");
}

/** text redacted, laid out as the host lays it out. */
export function redactConfig(text: string): string {
  return JSON.stringify(redactValue(JSON.parse(text), false), null, 2);
}

/** One RFC 6902 edit to doc: the edited document and the value that was at pointer. */
function edit(
  doc: unknown,
  op: string,
  pointer: string,
  value: unknown,
): { doc: unknown; before: unknown } {
  const path = segments(pointer);
  const last = path.pop()!;
  const root = structuredClone(doc);
  let parent: unknown = root;
  for (const seg of path) {
    const next = Array.isArray(parent)
      ? parent[Number(seg)]
      : parent !== null && typeof parent === "object"
        ? (parent as Record<string, unknown>)[seg]
        : undefined;
    if (next === undefined || next === null || typeof next !== "object")
      throw invalid(`nothing is at ${pointer} to ${op}`);
    parent = next;
  }
  if (Array.isArray(parent)) {
    const i = last === "-" ? parent.length : Number(last);
    const inRange = Number.isInteger(i) && i >= 0;
    if (op === "add") {
      if (!inRange || i > parent.length)
        throw invalid(`${pointer} is past the end of its array`);
      parent.splice(i, 0, value);
      return { doc: root, before: undefined };
    }
    if (!inRange || i >= parent.length)
      throw invalid(`nothing is at ${pointer} to ${op}`);
    const before = parent[i];
    if (op === "replace") parent[i] = value;
    else parent.splice(i, 1);
    return { doc: root, before };
  }
  if (parent === null || typeof parent !== "object")
    throw invalid(`nothing is at ${pointer} to ${op}`);
  const obj = parent as Record<string, unknown>;
  const had = Object.hasOwn(obj, last);
  const before = had ? obj[last] : undefined;
  if (op !== "add" && !had) throw invalid(`nothing is at ${pointer} to ${op}`);
  if (op === "remove") delete obj[last];
  else obj[last] = value;
  return { doc: root, before };
}

/**
 * The test host's config service: config text behind handles, answered
 * redacted, with the host's bounds on an edit. Nothing in it applies a
 * configuration.
 */
export class TestConfigService {
  readonly #config: TestConfig | undefined;
  readonly #handles = new Map<string, string>();
  #next = 0;

  constructor(config: TestConfig | undefined) {
    this.#config = config;
  }

  /** The text behind handle, unredacted, as the host serves it to the operator alone; undefined for a handle it doesn't hold. */
  text(handle: string): string | undefined {
    return this.#handles.get(handle);
  }

  #put(text: string): string {
    const h = `config-handle-${++this.#next}`;
    this.#handles.set(h, text);
    return h;
  }

  #get(handle: string): string {
    const text = this.#handles.get(handle);
    if (text === undefined)
      throw new ProtocolError(
        Code.NotFound,
        "the host no longer holds that configuration; read the base again",
      );
    return text;
  }

  /** Answers one config.* call as the host's config service does. */
  serve(method: string, raw: unknown): unknown {
    const c = this.#config;
    if (c === undefined)
      throw new ProtocolError(Code.Internal, "no configuration yet");
    switch (method) {
      case "config.base": {
        const out: ConfigBaseResult = {
          generation: c.generation ?? "1",
          hash: configHash(c.text),
          handle: this.#put(c.text),
          text: redactConfig(c.text),
        };
        if (c.folders !== undefined && c.folders.length > 0)
          out.folders = [...c.folders].sort();
        return out;
      }
      case "config.edit": {
        const p = params(ConfigEditParams, raw);
        // As extproc bounds one proposed edit.
        if (
          !p.pointer.startsWith("/") ||
          Buffer.byteLength(p.pointer, "utf8") > 512 ||
          /[\r\n]/.test(p.pointer)
        )
          throw invalid("pointer is a JSON pointer of at most 512 bytes");
        switch (p.op) {
          case "add":
          case "replace":
            if (
              p.value === undefined ||
              Buffer.byteLength(JSON.stringify(p.value), "utf8") > 64 << 10
            )
              throw invalid(`${p.op} needs a JSON value of at most 64 KiB`);
            break;
          case "remove":
            if (p.value !== undefined) throw invalid("remove takes no value");
            break;
          default:
            throw invalid("op is add, replace or remove");
        }
        const text = this.#get(p.handle);
        let doc: unknown;
        try {
          doc = JSON.parse(text);
        } catch {
          throw invalid("the config is not a JSON object");
        }
        const e = edit(doc, p.op, p.pointer, p.value);
        const next = JSON.stringify(e.doc, null, 2);
        const out: ConfigEditResult = {
          handle: this.#put(next),
          text: redactConfig(next),
        };
        const before = redactAt(p.pointer, e.before);
        if (before !== undefined) out.before = before;
        return out;
      }
      case "config.validate": {
        const p = params(ConfigHandleParams, raw);
        const text = this.#get(p.handle);
        const diags = c.validate
          ? c.validate(text)
          : objectText(text)
            ? []
            : [
                {
                  path: "",
                  code: "invalid",
                  message: "the configuration is not valid JSON",
                },
              ];
        const out: ConfigValidateResult = {};
        if (diags.length === 0) out.hash = configHash(text);
        else out.diagnostics = diags;
        return out;
      }
      case "config.trace": {
        const p = params(ConfigTraceParams, raw);
        if (
          p.scope === "" ||
          p.scope.length > 200 ||
          (p.sample ?? "").length > 200
        )
          throw invalid(
            "a scope's ID, and a sample's ID from the list a trace without one returns",
          );
        const text = this.#get(p.handle);
        return c.trace
          ? c.trace(text, p.scope, p.sample)
          : { error: "the test host traces no samples" };
      }
    }
    throw new ProtocolError(Code.Unsupported, method);
  }
}

function objectText(text: string): boolean {
  try {
    const v: unknown = JSON.parse(text);
    return v !== null && typeof v === "object" && !Array.isArray(v);
  } catch {
    return false;
  }
}

/**
 * The operator's side of a setup run on the test host (TestHost.setup):
 * what each setup.* callback answers, and what the run did. Prompts are
 * answered from answers in order and choices from choices; once either
 * runs out, or with noInput, the callback is refused as the host refuses
 * one without interactive input (unsupported), which the flow sees as
 * SetupNoInput.
 */
export interface TestSetupOptions {
  /** The flow's arguments. */
  args?: string[];
  /** The config file's text, when there is one. */
  config?: string;
  /** Default "/sdktest/work". */
  cwd?: string;
  /** Default the test host's state directory. */
  stateDir?: string;
  dryRun?: boolean;
  answers?: string[];
  choices?: number[];
  noInput?: boolean;
  /** Programs on the operator's PATH, by name. */
  paths?: Record<string, string>;
  /** Fails a command run_command runs, by its name: the message it fails with. */
  failing?: Record<string, string>;
}

/** What a setup run did, as the operator saw it. */
export interface TestSetupRecord {
  printed: string[];
  prompts: { question: string; default?: string; secret: boolean }[];
  choices: { question: string; options: string[] }[];
  opened: string[];
  /** Secrets stored, by name; each answers the reference "sdktest:<name>". */
  secrets: Record<string, string>;
  commands: { dir: string; name: string; args: string[] }[];
}

/** The test host's answers to one setup run's callbacks. */
export class TestSetupSession {
  readonly record: TestSetupRecord = {
    printed: [],
    prompts: [],
    choices: [],
    opened: [],
    secrets: {},
    commands: [],
  };
  readonly #o: TestSetupOptions;
  #answer = 0;
  #choice = 0;

  constructor(o: TestSetupOptions) {
    this.#o = o;
  }

  serve(method: string, raw: unknown): unknown {
    const noInput = () =>
      new ProtocolError(Code.Unsupported, "no interactive input");
    switch (method) {
      case "setup.print": {
        const p = params(SetupPrintParams, raw);
        this.record.printed.push(p.text);
        return {};
      }
      case "setup.prompt": {
        const p = params(SetupPromptParams, raw);
        this.record.prompts.push({
          question: p.question,
          ...(p.default ? { default: p.default } : {}),
          secret: p.secret === true,
        });
        const answers = this.#o.answers ?? [];
        if (this.#o.noInput || this.#answer >= answers.length) throw noInput();
        const v = answers[this.#answer++]!;
        return { value: v === "" ? (p.default ?? "") : v };
      }
      case "setup.choose": {
        const p = params(SetupChooseParams, raw);
        this.record.choices.push({
          question: p.question,
          options: [...p.options],
        });
        const choices = this.#o.choices ?? [];
        if (this.#o.noInput || this.#choice >= choices.length) throw noInput();
        const i = choices[this.#choice++]!;
        if (i < 0 || i >= p.options.length) throw invalid("no such option");
        return { index: i };
      }
      case "setup.open_url": {
        const p = params(SetupURLParams, raw);
        this.record.opened.push(p.url);
        return {};
      }
      case "setup.store_secret": {
        const p = params(SetupSecretParams, raw);
        if (p.name === "") throw invalid("a secret needs a name");
        this.record.secrets[p.name] = p.value;
        return { value: `sdktest:${p.name}` };
      }
      case "setup.look_path": {
        const p = params(SetupLookPathParams, raw);
        const path = this.#o.paths?.[p.name];
        return path === undefined ? {} : { value: path, found: true };
      }
      case "setup.run_command": {
        const p = params(SetupCommandParams, raw);
        this.record.commands.push({
          dir: p.dir,
          name: p.name,
          args: [...(p.args ?? [])],
        });
        const failure = this.#o.failing?.[p.name];
        if (failure !== undefined)
          throw new ProtocolError(Code.Internal, failure);
        return {};
      }
    }
    throw new ProtocolError(Code.Unsupported, method);
  }
}
