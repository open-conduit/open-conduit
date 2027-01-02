// The execution toolbelt, as an attempt's process reaches it: the host's
// API at the execution context's toolbelt endpoint (unix:///path, or
// https://host[:port][/path]), under its toolbelt token. It is not the
// extension protocol: this is what `os` and client.ToolbeltCall speak.
//
// One Toolbelt is one turn. A call whose result carries a wait has parked
// the run (the core wait, or any operation that parks it, such as a
// package's wait operation): the host has released the run's authority,
// so the turn is over, and every later call is refused here without
// reaching the host, as the chat-completions executor ends its turn. A
// declared outcome ends it too.

import { readFile } from "node:fs/promises";
import { request as httpRequest } from "node:http";
import { request as httpsRequest } from "node:https";
import type { ExecutionContext, Payload } from "./wire.ts";

/** The Wait a parking call registered (client.Wait). */
export interface ToolWait {
  id: string;
  work_id?: string;
  execution_id?: string;
  state?: string;
  /** What the Wait is for, in its owner's words. */
  description?: string;
  due_at?: string;
  [field: string]: unknown;
}

/** One toolbelt call's answer (client.ToolResult): what the operation returns, and the wait when it parked the run. */
export interface ToolResult {
  event?: Record<string, unknown>;
  work?: Record<string, unknown>;
  wait?: ToolWait;
  context?: Payload;
  output?: Payload;
}

/** The toolbelt refused a call: the host's status, code and message. */
export class ToolbeltError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(`toolbelt: ${status} ${code}: ${message}`);
    this.name = "ToolbeltError";
    this.status = status;
    this.code = code;
  }
}

/** A call after the turn ended, which never reached the host. */
export class TurnEnded extends Error {
  readonly by: string;
  constructor(by: string, operation: string) {
    super(`toolbelt: not run: the turn ended with ${by} (${operation})`);
    this.name = "TurnEnded";
    this.by = by;
  }
}

/** How a turn ended: the operation that ended it, and the wait it parked on. */
export interface TurnEnd {
  /** The operation whose result ended the turn. */
  operation: string;
  /** "wait" when a call parked the run, "declare_outcome" when one declared the outcome. */
  by: "wait" | "declare_outcome";
  wait?: ToolWait;
  /** The wait's description, or the declared summary. */
  summary: string;
}

export interface ToolbeltOptions {
  /** unix:///absolute/path or https://host[:port][/path]. */
  endpoint: string;
  /** The bearer token; tokenFile is read at each call instead when set, since the host rotates it. */
  token?: string;
  tokenFile?: string;
}

export interface CallOptions {
  /** The idempotency key: the host replays a request ID within one execution rather than running it again. */
  requestId?: string;
  signal?: AbortSignal;
}

const builtins = new Set([
  "read_context",
  "emit",
  "wait",
  "declare_outcome",
  "create_work",
  "cancel_work",
]);

/** The toolbelt of an attempt, from its execution context, or undefined when it has none. */
export function toolbelt(c: ExecutionContext): Toolbelt | undefined {
  if (!c.toolbelt_endpoint || !(c.toolbelt_token || c.toolbelt_token_file))
    return undefined;
  return new Toolbelt({
    endpoint: c.toolbelt_endpoint,
    ...(c.toolbelt_token ? { token: c.toolbelt_token } : {}),
    ...(c.toolbelt_token_file ? { tokenFile: c.toolbelt_token_file } : {}),
  });
}

/** One turn's toolbelt. */
export class Toolbelt {
  readonly #o: ToolbeltOptions;
  readonly #base: URL;
  readonly #socket: string | undefined;
  #ended: TurnEnd | undefined;

  constructor(o: ToolbeltOptions) {
    if (!o.token && !o.tokenFile) throw new Error("toolbelt: no token");
    this.#o = o;
    if (o.endpoint.startsWith("unix://")) {
      const path = o.endpoint.slice("unix://".length);
      if (!path.startsWith("/"))
        throw new Error("toolbelt: endpoint must be unix:///absolute/path");
      this.#socket = path;
      this.#base = new URL("http://localhost/v1/");
    } else {
      const u = new URL(o.endpoint);
      if (u.protocol !== "https:" || u.search || u.hash || u.username)
        throw new Error(
          "toolbelt: endpoint must be unix:///absolute/path or https://host[:port][/path]",
        );
      u.pathname = `${u.pathname.replace(/\/+$/, "")}/v1/`;
      this.#base = u;
    }
  }

  /** How the turn ended, once a call parked the run or declared its outcome. */
  get ended(): TurnEnd | undefined {
    return this.#ended;
  }

  /**
   * Calls an operation with its wire input: a builtin's own (wait's
   * { description, types, ... }), an extension operation's { data }. Once
   * the turn has ended it throws TurnEnded without calling.
   */
  async call(
    operation: string,
    input: unknown,
    o: CallOptions = {},
  ): Promise<ToolResult> {
    if (this.#ended !== undefined)
      throw new TurnEnded(this.#ended.by, this.#ended.operation);
    const out = (await this.#request(
      "POST",
      "toolbelt/call",
      {
        operation,
        ...(input === undefined ? {} : { input }),
        ...(o.requestId ? { request_id: o.requestId } : {}),
      },
      o.signal,
    )) as ToolResult;
    const result: ToolResult = out ?? {};
    if (result.wait !== undefined && result.wait !== null) {
      this.#ended = {
        operation,
        by: operation === "declare_outcome" ? "declare_outcome" : "wait",
        wait: result.wait,
        summary: result.wait.description ?? "",
      };
    } else if (operation === "declare_outcome") {
      const summary = (input as { summary?: unknown } | undefined)?.summary;
      this.#ended = {
        operation,
        by: "declare_outcome",
        summary: typeof summary === "string" ? summary : "",
      };
    }
    return result;
  }

  /** Calls an extension's operation with data as its input's data. */
  operation(name: string, data: unknown, o?: CallOptions): Promise<ToolResult> {
    if (builtins.has(name))
      throw new Error(`toolbelt: ${name} is a builtin: use call`);
    return this.call(name, { data: data ?? {} }, o);
  }

  /** The Work's context and the run's inputs (read_context). */
  async readContext(o?: CallOptions): Promise<Payload | undefined> {
    return (await this.call("read_context", {}, o)).context;
  }

  /** Parks the run until an Event of types (on the Work's keys) or the timeout comes, ending the turn. */
  wait(
    w: {
      description?: string;
      types?: string[];
      timeout?: string;
      [field: string]: unknown;
    },
    o?: CallOptions,
  ): Promise<ToolResult> {
    return this.call("wait", w, o);
  }

  /** Declares the attempt's outcome, ending the turn. */
  declareOutcome(
    kind: "completed" | "failed" | "handoff",
    summary: string,
    o?: CallOptions,
  ): Promise<ToolResult> {
    return this.call("declare_outcome", { kind, summary }, o);
  }

  /** What the token is granted: guidance, operation docs and every granted name (client.ToolbeltGuide). */
  async guide(signal?: AbortSignal): Promise<{
    guidance: string[];
    operations: {
      name: string;
      summary?: string;
      input?: unknown;
      answers?: string[];
    }[];
    granted: string[];
  }> {
    const g = (await this.#request(
      "GET",
      "toolbelt/guidance",
      undefined,
      signal,
    )) as Record<string, unknown> | null;
    return {
      guidance: Array.isArray(g?.guidance) ? (g.guidance as string[]) : [],
      operations: Array.isArray(g?.operations)
        ? (g.operations as { name: string }[])
        : [],
      granted: Array.isArray(g?.granted) ? (g.granted as string[]) : [],
    };
  }

  async #token(): Promise<string> {
    if (this.#o.tokenFile) {
      // As client.ReadTokenFile reads it: the daemon's {"token_id", "token"}, or the bare token.
      const raw = (await readFile(this.#o.tokenFile, "utf8")).trim();
      if (raw.startsWith("{")) {
        let token: unknown;
        try {
          token = (JSON.parse(raw) as { token?: unknown }).token;
        } catch {
          token = undefined;
        }
        if (typeof token !== "string" || token === "")
          throw new Error("toolbelt: the token file is malformed");
        return token;
      }
      if (raw === "" || /\s/.test(raw))
        throw new Error("toolbelt: the token file is malformed");
      return raw;
    }
    return this.#o.token!;
  }

  async #request(
    method: string,
    path: string,
    body: unknown,
    signal?: AbortSignal,
  ): Promise<unknown> {
    const token = await this.#token();
    const u = new URL(path, this.#base);
    const payload = body === undefined ? undefined : JSON.stringify(body);
    const headers: Record<string, string> = {
      Authorization: `Bearer ${token}`,
    };
    if (payload !== undefined) headers["Content-Type"] = "application/json";
    const { status, text } = await new Promise<{
      status: number;
      text: string;
    }>((resolve, reject) => {
      const send = u.protocol === "https:" ? httpsRequest : httpRequest;
      const req = send(
        u,
        {
          method,
          headers,
          ...(this.#socket ? { socketPath: this.#socket } : {}),
          ...(signal ? { signal } : {}),
        },
        (res) => {
          const chunks: Buffer[] = [];
          let size = 0;
          res.on("data", (c: Buffer) => {
            size += c.length;
            if (size > 64 << 20) {
              req.destroy(new Error("toolbelt: answer too large"));
              return;
            }
            chunks.push(c);
          });
          res.on("end", () =>
            resolve({
              status: res.statusCode ?? 0,
              text: Buffer.concat(chunks).toString("utf8"),
            }),
          );
          res.on("error", reject);
        },
      );
      req.on("error", reject);
      req.end(payload);
    });
    let env: { data?: unknown; error?: { code?: string; message?: string } };
    try {
      env = text === "" ? {} : JSON.parse(text);
    } catch {
      env = {};
    }
    if (status >= 400) {
      const e = env.error;
      if (!e?.code)
        throw new ToolbeltError(status, "http_error", `status ${status}`);
      throw new ToolbeltError(status, e.code, e.message ?? "");
    }
    return env.data ?? null;
  }
}
