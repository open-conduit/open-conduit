// Errors that cross the wire, as protocol/errors.go defines them: an
// authored error is a stable code and a short, secret-free message, sent as
// JSON-RPC code -32000 with data.code. Anything else crosses as "internal"
// with no detail, which stays in the sender's own log (stderr).

/** The protocol's own error codes (protocol/protocol.go). */
export const Code = {
  UnsupportedVersion: "unsupported_protocol_version",
  MethodNotFound: "method_not_found",
  Invalid: "invalid",
  Unsupported: "unsupported",
  Unauthorized: "unauthorized",
  Undeclared: "undeclared",
  NotFound: "not_found",
  Conflict: "conflict",
  LeaseLost: "lease_lost",
  CausalLimit: "causal_limit",
  NotAdoptable: "not_adoptable",
  AdoptionUnavailable: "adoption_unavailable",
  NotAccepting: "not_accepting",
  NothingToAttach: "nothing_to_attach",
  NotLive: "not_live",
  NoContinuity: "no_continuity",
  NoAccount: "no_account",
  ResourceSetup: "resource_setup_failed",
  ResourceNotFound: "resource_not_found",
  ResourceExhausted: "resource_exhausted",
  ResourceVersion: "resource_version",
  ServiceUnavailable: "service_unavailable",
  SandboxDenied: "sandbox_denied",
  SandboxUnavailable: "sandbox_unavailable",
  ContainerRunning: "container_running",
  ContainerUnconfirmed: "container_unconfirmed",
  ContainerFailed: "container_failed",
  SiteUnavailable: "site_unavailable",
  SiteGone: "site_gone",
  NoCapacity: "no_capacity",
  RetryAfter: "retry_after",
  Reentrant: "reentrant_call",
  Overloaded: "overloaded",
  Cancelled: "cancelled",
  ShuttingDown: "shutting_down",
  Internal: "internal",
  Schema: "unreadable_schema",
  KVDowngrade: "kv_downgrade",
};

const known = new Set<string>(Object.values(Code));

/** Reports whether code is one of the protocol's own codes. */
export function isProtocolCode(code: string): boolean {
  return known.has(code);
}

/**
 * An authored protocol error: one of the protocol's own codes. The host
 * refuses with these (not_found from kv.get is never thrown; conflict from
 * kv.commit is), and an extension may throw one to refuse a host request.
 */
export class ProtocolError extends Error {
  readonly code: string;
  /** The message as it crossed the wire. */
  readonly detail: string;
  readonly resetAt: string | undefined;
  /** A config refusal's diagnostics (ConfigError), as they crossed. */
  readonly diagnostics: ConfigDiagnostic[];
  constructor(
    code: string,
    detail = "",
    resetAt?: string,
    diagnostics: ConfigDiagnostic[] = [],
  ) {
    super(detail === "" ? `protocol: ${code}` : `protocol: ${code}: ${detail}`);
    this.name = "ProtocolError";
    this.code = code;
    this.detail = detail;
    this.resetAt = resetAt;
    this.diagnostics = diagnostics;
  }
}

/**
 * A container provider's refusal for want of room
 * (extension.NoCapacityError): throw one from place, plan or create. The
 * reason is a line for the Work's history. The host holds the Work, spends
 * no retry and tries again at resetAt, or after a delay of its own.
 *
 * inUse says the containers the host already has from the provider are why
 * there is no room, so removing one may make some: the host then tries the
 * Work that has waited longest as soon as it removes one. Leave it out for
 * a reason a removal doesn't fix, such as a quota used up.
 *
 * reasonCode is the provider's own word for why, for a reason worth telling
 * the person who asked: a lower-case word, then digits, "-" or "_" too, at
 * most 64 characters, or the host ignores it. Naming one says that the reason
 * is fit to show to that person. A pool that is only busy names none. endsAt
 * is when the cause ends, however far off; resetAt stays when to ask again.
 */
export class NoCapacityError extends ProtocolError {
  readonly inUse: boolean;
  readonly reasonCode: string | undefined;
  readonly endsAt: string | undefined;
  constructor(
    reason = "",
    { resetAt, inUse = false, reasonCode, endsAt }: NoCapacityOptions = {},
  ) {
    super(Code.NoCapacity, reason, resetAt);
    this.name = "NoCapacityError";
    this.inUse = inUse;
    this.reasonCode = reasonCode;
    this.endsAt = endsAt;
  }
}

/**
 * A service a request depends on didn't answer (extension.OutageError): it
 * couldn't be reached, cut the connection off, or said the fault was its own (a
 * 5xx). Throw one from a resource provider's acquire, or from any call of a
 * container provider whose engine didn't answer. The host holds the Work when its
 * attempt fails, spends no retry and tries again until the service answers. One that refused what it was asked has answered.
 *
 * service is what tells it from the provider's others and what a sentence calls
 * it, such as a Git host's name: Work that met the same one waits together. The
 * reason is a line for the Work's history. Both are shown, so neither is ever a
 * credential.
 */
export class OutageError extends ProtocolError {
  readonly service: string;
  constructor(service: string, reason = "") {
    super(Code.ServiceUnavailable, reason);
    this.name = "OutageError";
    this.service = service;
  }
}

/** What a NoCapacityError may say besides its reason. */
export interface NoCapacityOptions {
  resetAt?: string | undefined;
  inUse?: boolean | undefined;
  reasonCode?: string | undefined;
  endsAt?: string | undefined;
}

/**
 * One thing wrong with a config object (extension.ConfigDiagnostic): the
 * JSON pointer of the field within the object ("/jobs/1/cron", "" for the
 * object itself), a stable snake_case code and a message saying what is
 * wrong and what is allowed. The host shows it to the operator, so the
 * message must never quote a configured value.
 */
export interface ConfigDiagnostic {
  path: string;
  code: string;
  message: string;
  /**
   * A rule added after the extension had accepted configs that break it. It
   * refuses a config someone is applying, as any other. One that was applied
   * before still loads, so an upgrade doesn't stop a daemon: keep treating it
   * as you did.
   */
  later?: boolean | undefined;
}

/**
 * A refusal of a config object that says why: throw one from an entry
 * type's validate hook and the host reports each diagnostic at its field's
 * full path. Anything else thrown is reported only as invalid.
 */
export class ConfigError extends Error {
  readonly diagnostics: ConfigDiagnostic[];
  constructor(diagnostics: ConfigDiagnostic[]);
  constructor(path: string, code: string, message: string);
  constructor(
    first: ConfigDiagnostic[] | string,
    code?: string,
    message?: string,
  ) {
    const diagnostics =
      typeof first === "string"
        ? [{ path: first, code: code ?? "", message: message ?? "" }]
        : first;
    super(
      "invalid config: " +
        diagnostics
          .map((d) => `${d.path || "config"}: ${d.code}: ${d.message}`)
          .join("; "),
    );
    this.name = "ConfigError";
    this.diagnostics = diagnostics;
  }
}

/** The JSON pointer of a path of object keys and array indexes. */
export function pointer(...parts: (string | number)[]): string {
  return parts
    .map((p) => "/" + String(p).replaceAll("~", "~0").replaceAll("/", "~1"))
    .join("");
}

/**
 * An operation's refusal, which reaches the calling agent verbatim: a code
 * of the extension's own ([a-z][a-z0-9_]*) and a message the agent reads.
 * Throw one from an operation handler; anything else thrown is "internal".
 */
export class OperationError extends Error {
  readonly code: string;
  constructor(code: string, message: string) {
    super(message);
    this.name = "OperationError";
    this.code = code;
  }
}

/**
 * A secret provider's safe answer for a reference it can't serve, or a
 * write or delete it won't make (extension.SecretRefusal): throw one from
 * a secret scheme's serve, store or delete. The operator is shown the
 * code, so it must never carry the value, the reference or the manager's
 * error text: lower-case letters, digits and underscores, at most 64
 * characters (validSecretCode). The host reports an invalid code as
 * provider_refused, and anything else thrown as provider_failed.
 */
export class SecretRefusal extends Error {
  readonly code: string;
  constructor(code: string) {
    super(`secret refused: ${code}`);
    this.name = "SecretRefusal";
    this.code = code;
  }
}

/** The refusal code of a write or delete that would touch a value its owner didn't store (extension.SecretUnowned). */
export const SecretUnowned = "exists_unowned";

/** Reports whether code is a safe secret refusal code (extension.ValidSecretCode). */
export function validSecretCode(code: string): boolean {
  return /^[a-z][a-z0-9_]{0,63}$/.test(code);
}

/**
 * A credential verifier's refusal of a credential (extension.ErrUnauthorized):
 * throw one from a verifier's verify for a credential its issuer didn't
 * sign or that isn't valid now. It crosses as unauthorized with a fixed
 * message, so neither the credential nor the reason reaches the host's
 * log; the host answers the request 401 whatever the reason. Anything
 * else thrown crosses as internal, which the host refuses the same way.
 */
export class CredentialRefusal extends Error {
  constructor(reason = "credential refused") {
    super(reason);
    this.name = "CredentialRefusal";
  }
}

/** The error a request answered after its caller cancelled it. */
export class CancelledError extends Error {
  constructor() {
    super("request cancelled");
    this.name = "CancelledError";
  }
}

/** The connection to the host closed (it exited, or the stream broke). */
export class TransportError extends Error {
  constructor(reason = "transport closed") {
    super(`protocol: ${reason}`);
    this.name = "TransportError";
  }
}

/**
 * Decode returns the error for an authored error received from the host.
 * own says the code is the sender's own (an OperationError's), even when it
 * is spelled like one of the protocol's (protocol.Error.Own). capacity is what
 * a no_capacity error carries besides its message and resetAt, and service what
 * a service_unavailable one does.
 */
export function decode(
  code: string,
  message: string,
  resetAt?: string,
  diagnostics: ConfigDiagnostic[] = [],
  capacity: Omit<NoCapacityOptions, "resetAt"> = {},
  own = false,
  service = "",
): Error {
  if (own) return new OperationError(code, message);
  if (code === Code.NoCapacity)
    return new NoCapacityError(message, { ...capacity, resetAt });
  if (code === Code.ServiceUnavailable)
    return new OutageError(service, message);
  return isProtocolCode(code)
    ? new ProtocolError(
        code,
        message,
        resetAt,
        code === Code.Invalid ? diagnostics : [],
      )
    : new OperationError(code, message);
}

/** What a capacity refusal carries besides its reason and resetAt. */
function capacityOf(err: NoCapacityError): {
  inUse?: boolean;
  reasonCode?: string;
  endsAt?: string;
} {
  return {
    ...(err.inUse ? { inUse: true } : {}),
    ...(err.reasonCode ? { reasonCode: err.reasonCode } : {}),
    ...(err.endsAt ? { endsAt: err.endsAt } : {}),
  };
}

/** What of a diagnostic crosses the wire. */
export const wireDiagnostic = ({ path, code, message }: ConfigDiagnostic) => ({
  path,
  code,
  message,
});

/** The code and message an error crosses the wire with. */
export function encode(err: unknown): {
  code: string;
  message: string;
  own?: boolean;
  resetAt?: string;
  inUse?: boolean;
  reasonCode?: string;
  endsAt?: string;
  service?: string;
  diagnostics?: ConfigDiagnostic[];
} {
  if (err instanceof ConfigError && err.diagnostics.length > 0)
    return {
      code: Code.Invalid,
      message: "invalid config",
      diagnostics: err.diagnostics.map(wireDiagnostic),
    };
  if (err instanceof ProtocolError) {
    const message = err.detail === "" ? err.code : err.detail;
    return {
      code: err.code,
      message,
      ...(err.resetAt === undefined ? {} : { resetAt: err.resetAt }),
      ...(err instanceof NoCapacityError ? capacityOf(err) : {}),
      ...(err instanceof OutageError && err.service
        ? { service: err.service }
        : {}),
    };
  }
  if (err instanceof OperationError)
    return { code: err.code, message: err.message, own: true };
  if (
    err instanceof CancelledError ||
    (err instanceof Error && err.name === "AbortError")
  ) {
    return { code: Code.Cancelled, message: "request cancelled" };
  }
  return { code: Code.Internal, message: "internal error" };
}
