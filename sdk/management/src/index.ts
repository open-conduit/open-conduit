// A typed client of Open Conduit's management API: the routes, requests and
// responses are the ones the daemon publishes (site/public/openapi/
// management-v1.json, generated from its route table), so a client built
// against one daemon version is checked against what it serves.
import { request as httpRequest } from "node:http";
import { readFile } from "node:fs/promises";
import { homedir } from "node:os";
import { join } from "node:path";
import createClient, { type Client, type Middleware } from "openapi-fetch";
import type { components, paths } from "./schema.ts";

export type { components, operations, paths } from "./schema.ts";

/** A schema the description names, such as `Work` or `RunList`. */
export type Schema<Name extends keyof components["schemas"]> =
  components["schemas"][Name];

/** The management API, typed by its routes. */
export type ManagementClient = Client<paths>;

export interface ManagementOptions {
  /** The operator credential sent as `Authorization: Bearer`. */
  token: string;
  /**
   * The management socket to call over. The default when `baseUrl` is not
   * given: `OPEN_CONDUIT_SOCKET`, else `<state>/management.sock`.
   */
  socketPath?: string;
  /** A management listener's base URL, to call over the network instead. */
  baseUrl?: string;
  /**
   * Act for a person signed in to this client (`KIND:ID`), from a
   * credential issued with `act_for` that kind.
   */
  subject?: string;
  /** Act for an operator by their own credential, in place of `subject`. */
  subjectToken?: string;
  /** The fetch to call with; the default is the socket's, or global fetch. */
  fetch?: (request: Request) => Promise<Response>;
}

/**
 * A client of the management API. Every call returns openapi-fetch's
 * `{data, error, response}`: a success's `data` is the API's envelope,
 * `{data: …}`, and a failure's `error` is `{error: {code, message,
 * request_id}}`. `unwrap` turns one into its data or a ManagementError.
 */
export function createManagementClient(
  options: ManagementOptions,
): ManagementClient {
  const socketPath =
    options.baseUrl === undefined
      ? (options.socketPath ?? defaultSocketPath())
      : undefined;
  const fetch =
    options.fetch ??
    (socketPath === undefined ? globalThis.fetch : socketFetch(socketPath));
  const client = createClient<paths>({
    baseUrl: options.baseUrl ?? "http://localhost",
    fetch,
  });
  const auth: Middleware = {
    onRequest({ request }) {
      request.headers.set("Authorization", `Bearer ${options.token}`);
      if (options.subject !== undefined) {
        request.headers.set("Open-Conduit-Subject", options.subject);
      }
      if (options.subjectToken !== undefined) {
        request.headers.set("Open-Conduit-Subject-Token", options.subjectToken);
      }
      return request;
    },
  };
  client.use(auth);
  return client;
}

/** The API's error body. */
export type ErrorBody = Schema<"Error">;

/** A failed management API call: its status, code and request ID. */
export class ManagementError extends Error {
  readonly status: number;
  readonly code: string;
  readonly requestId: string;
  readonly details: unknown;
  constructor(status: number, body: ErrorBody | undefined) {
    super(body?.error.message ?? `management API answered ${status}`);
    this.name = "ManagementError";
    this.status = status;
    this.code = body?.error.code ?? "unknown";
    this.requestId = body?.error.request_id ?? "";
    this.details = body?.error.details;
  }
}

/**
 * The data of a call's success envelope, or a ManagementError for its
 * failure: `const work = await unwrap(client.GET("/v1/work/{id}", …))`.
 */
export async function unwrap<T>(
  call: Promise<{
    data?: { data: T };
    error?: unknown;
    response: Response;
  }>,
): Promise<T> {
  const { data, error, response } = await call;
  if (data === undefined || error !== undefined) {
    throw new ManagementError(response.status, error as ErrorBody | undefined);
  }
  return data.data;
}

/**
 * The management socket's default path: `OPEN_CONDUIT_SOCKET`, else
 * `management.sock` in `$XDG_STATE_HOME/open-conduit`, else in
 * `~/.local/state/open-conduit`.
 */
export function defaultSocketPath(
  env: Record<string, string | undefined> = process.env,
): string {
  if (env.OPEN_CONDUIT_SOCKET) {
    return env.OPEN_CONDUIT_SOCKET;
  }
  return join(stateDir(env), "management.sock");
}

function stateDir(env: Record<string, string | undefined>): string {
  return env.XDG_STATE_HOME
    ? join(env.XDG_STATE_HOME, "open-conduit")
    : join(homedir(), ".local", "state", "open-conduit");
}

/**
 * The token of an operator credential file: `{"token_id", "token"}`, such
 * as the owner's `<state>/private/operator.token` or one `open-conduit auth
 * add --out` wrote.
 */
export async function readTokenFile(path?: string): Promise<string> {
  const file = path ?? join(stateDir(process.env), "private", "operator.token");
  const parsed: unknown = JSON.parse(await readFile(file, "utf8"));
  const token = (parsed as { token?: unknown }).token;
  if (typeof token !== "string" || token === "") {
    throw new Error(`${file} holds no credential`);
  }
  return token;
}

// Statuses whose response has no body, which Response refuses one for.
const bodiless = new Set([101, 103, 204, 205, 304]);

/** A fetch that sends each request over the Unix socket at socketPath. */
export function socketFetch(
  socketPath: string,
): (request: Request) => Promise<Response> {
  return async (request) => {
    const url = new URL(request.url);
    const body =
      request.body === null
        ? undefined
        : Buffer.from(await request.arrayBuffer());
    const headers: Record<string, string> = {};
    request.headers.forEach((value, key) => {
      headers[key] = value;
    });
    if (body !== undefined) {
      headers["content-length"] = String(body.length);
    }
    return new Promise<Response>((resolve, reject) => {
      const req = httpRequest(
        {
          socketPath,
          method: request.method,
          path: url.pathname + url.search,
          headers,
          signal: request.signal,
        },
        (res) => {
          const chunks: Buffer[] = [];
          res.on("data", (chunk: Buffer) => chunks.push(chunk));
          res.on("error", reject);
          res.on("end", () => {
            const status = res.statusCode ?? 500;
            const out = new Headers();
            for (const [key, value] of Object.entries(res.headers)) {
              if (Array.isArray(value)) {
                for (const v of value) out.append(key, v);
              } else if (value !== undefined) {
                out.set(key, value);
              }
            }
            resolve(
              new Response(
                bodiless.has(status) ? null : Buffer.concat(chunks),
                {
                  status,
                  statusText: res.statusMessage ?? "",
                  headers: out,
                },
              ),
            );
          });
        },
      );
      req.on("error", reject);
      req.end(body);
    });
  };
}
