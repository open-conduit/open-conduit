// The extension's client for the scoped extension-to-host methods, as
// protocol/sdk/host.go offers them. The host binds every call to the
// identity it started the process with, so nothing here can name another
// extension's namespaces or scopes.

import { Code, ProtocolError } from "./errors.ts";
import { MaxChunkBytes } from "./jsonrpc.ts";
import { type Infer, type Type, matches, t } from "./schema.ts";
import {
  AcceptedEvent,
  ArtifactCreateResult,
  ArtifactReadResult,
  ArtifactRef,
  ConfigBaseResult,
  ConfigEditResult,
  ConfigTraceResult,
  ConfigValidateResult,
  EntrySandboxResult,
  type Event,
  EventAcceptResult,
  EventsPage,
  EventRenderResult,
  Execution,
  IngressDeliverResult,
  type Key,
  type KVCheck,
  type LeaseRef,
  type Opened,
  type KVDelete,
  KVGetResult,
  KVListResult,
  PendingInput,
  ProbeListResult,
  ProbeRunResult,
  type ProbeInfo,
  RequestListResult,
  HoldStatus,
  RetryStatus,
  StartDelay,
  ActionListResult,
  ActionSubmitResult,
  type ActionOffer,
  type RequestOffer,
  type SandboxLaunch,
  type SandboxNeeds,
  type SandboxPlan,
  type StateParams,
  ScopeAuthorizeResult,
  SecretResolveResult,
  SecretKeptResult,
  SecretUnresolvedResult,
  type UnresolvedSecret,
  TargetResolveResult,
  type Timer,
  type ToolbeltFile,
  Work,
  WorkCancelResult,
  WorkSettleHoldResult,
  type WorkCursor,
  WorksPage,
} from "./wire.ts";

/** The most Work one state.works page holds (protocol.MaxWorksPage). */
export const MaxWorksPage = 1000;

/**
 * What a state.works read selects (storage.WorkQuery): Work in any of
 * `states`, of `scopeId`, `kind`, `parentId`, any of `sources` and
 * `executor`, updated at or after `updatedSince` (an RFC 3339 time), owning a
 * correlation key of `keyPrefix`'s source that begins with its external ID.
 * `order` is "created", "-created", "updated" or "-updated".
 */
export interface WorksQuery {
  scopeId?: string;
  states?: string[];
  kind?: string;
  parentId?: string;
  sources?: string[];
  executor?: string;
  updatedSince?: string;
  keyPrefix?: Key;
  order?: "created" | "-created" | "updated" | "-updated";
  limit?: number;
}

/**
 * What a state.events read selects: Events after the sequence `after`, of
 * `type`, of `source` (the Event's own, whatever its key's), accepted into
 * one of `scopes` and carrying the key `correlation`.
 * Each one left out selects every Event of the configured scopes, and a
 * scope that isn't one of those selects none.
 */
export interface EventsQuery {
  after?: number;
  type?: string;
  source?: string;
  scopes?: string[];
  correlation?: Key;
  /** The most Events to answer, up to 1000 (also what leaving it out asks for). */
  limit?: number;
}

const maxEventsPage = 1000;

/** Whether w owns a correlation key of prefix's source that begins with it. */
export const ownsUnder = (w: Work, prefix: Key | undefined): boolean =>
  prefix === undefined ||
  (w.correlation_keys ?? []).some(
    (k) =>
      k.source === prefix.source &&
      k.external_id.startsWith(prefix.external_id),
  );

/** Makes one extension-to-host call; the result is decoded by the caller. */
export type Caller = (
  method: string,
  params: unknown,
  signal?: AbortSignal,
) => Promise<unknown>;

/** A KV value: bytes, or a string stored as its UTF-8 bytes. */
export type Value = Uint8Array | string;

/** A KV entry and its version, which a later commit can require unchanged. */
export interface Entry {
  key: string;
  value: Uint8Array;
  version: string;
}

export interface Put {
  namespace: string;
  key: string;
  value: Value;
}

/** A precondition batch, applied atomically: a failed check changes nothing. */
export interface Batch {
  checks?: KVCheck[];
  puts?: Put[];
  deletes?: KVDelete[];
}

/**
 * A batch, and the attempt's lease it is written under: the host applies it
 * only while that lease is held. A batch of only a lease asks whether it is.
 */
export interface Commit extends Batch {
  lease?: LeaseRef;
  /**
   * What the extension's operations made for Work that other Work may come to
   * own: an issue, a thread. The host records each with the batch, so it can
   * show that one Work led to another. Keys are in the extension's own source
   * namespace. Leave them out while they aren't known, and declare the item
   * again under the same id once they are.
   */
  opened?: Opened[];
}

/** A delivery to push to a source: a webhook's body, say. */
export interface DeliveryInput {
  /** The sender's delivery ID: a retry carries the same one. */
  id: string;
  /** When it was received (default now). */
  receivedAt?: string;
  contentType?: string;
  body?: Value;
}

/** One Event derived from parent, committed atomically with the batch. */
export interface Accept extends Batch {
  scopeId: string;
  parent: string;
  event: Event;
}

const Empty = t.any();

export class Host {
  readonly #call: Caller;
  readonly #dirs: () => { stateDir: string; configDir: string };

  /** dirs answers what the host named at initialize; without it both are "". */
  constructor(
    call: Caller,
    dirs: () => { stateDir: string; configDir: string } = () => ({
      stateDir: "",
      configDir: "",
    }),
  ) {
    this.#call = call;
    this.#dirs = dirs;
  }

  /** The extension's private state directory the host named at initialize. */
  get stateDir(): string {
    return this.#dirs().stateDir;
  }

  /** The operator's config file's directory the host named at initialize ("" for none), against which a relative path in a config resolves. */
  get configDir(): string {
    return this.#dirs().configDir;
  }

  /** Makes any extension-to-host call, decoding its result through result. */
  async call<S extends Type<unknown>>(
    method: string,
    params: unknown,
    result: S,
    signal?: AbortSignal,
  ): Promise<Infer<S>> {
    const out = await this.#call(method, params, signal);
    // A result that doesn't match is refused, as the Go SDK's decoding refuses it.
    if (!matches(result, out))
      throw new ProtocolError(Code.Invalid, `malformed ${method} result`);
    return out;
  }

  /** Runs one of the extension's own tasks on the host's next pass. */
  async wakeTask(task: string, signal?: AbortSignal): Promise<void> {
    await this.#call("task.wake", { task }, signal);
  }

  /** A KV value and its version, or undefined when the key is absent. */
  async get(
    namespace: string,
    key: string,
    signal?: AbortSignal,
  ): Promise<Entry | undefined> {
    const out = await this.call(
      "kv.get",
      { namespace, key },
      KVGetResult,
      signal,
    );
    return out.found ? entry(out.entry) : undefined;
  }

  /**
   * The entries under prefix, in lexical key order, however many there are:
   * they are asked for a page at a time. Each page is read on its own, so a
   * key written meanwhile may or may not be among them.
   */
  async list(
    namespace: string,
    prefix = "",
    signal?: AbortSignal,
  ): Promise<Entry[]> {
    const all: Entry[] = [];
    let after = "";
    for (;;) {
      const out = await this.call(
        "kv.list",
        {
          namespace,
          paged: true,
          ...(prefix === "" ? {} : { prefix }),
          ...(after === "" ? {} : { after }),
        },
        KVListResult,
        signal,
      );
      all.push(...(out.entries ?? []).map(entry));
      // A host that predates pages answers every entry and no next.
      if (out.next === undefined || out.next === "") return all;
      if (out.next === after)
        throw new Error("kv.list: the host's pages don't advance");
      after = out.next;
    }
  }

  /**
   * Applies a batch atomically; a failed check throws ProtocolError conflict,
   * and a lease no longer held lease_lost. On a host that can't check a lease
   * a commit with one throws unsupported and writes nothing.
   */
  async commit(b: Commit, signal?: AbortSignal): Promise<void> {
    if (b.lease) {
      // A host that predates the field would drop it and write unfenced, but
      // refuses a batch of nothing else as empty, so ask that first.
      try {
        await this.call("kv.commit", { lease: b.lease }, Empty, signal);
      } catch (err) {
        if (err instanceof ProtocolError && err.code === Code.Invalid)
          throw new ProtocolError(
            Code.Unsupported,
            "this host can't fence a commit with a lease",
          );
        throw err;
      }
    }
    const { puts, ...rest } = batchFields(b);
    await this.call(
      "kv.commit",
      {
        ...(b.lease ? { lease: b.lease } : {}),
        ...rest,
        ...(puts === undefined ? {} : { puts }),
        ...(b.opened?.length ? { opened: b.opened } : {}),
      },
      Empty,
      signal,
    );
  }

  /**
   * Reads a key, applies fn and commits with a version check, retrying when
   * another writer got there first. fn returns undefined to delete the key.
   */
  async update(
    namespace: string,
    key: string,
    fn: (
      old: Uint8Array | undefined,
    ) => Value | undefined | Promise<Value | undefined>,
    signal?: AbortSignal,
  ): Promise<void> {
    for (let attempt = 0; attempt < 16; attempt++) {
      const old = await this.get(namespace, key, signal);
      const value = await fn(old?.value);
      const check: KVCheck =
        old === undefined
          ? { namespace, key, absent: true }
          : { namespace, key, version: old.version };
      const b: Batch =
        value === undefined
          ? { checks: [check], deletes: [{ namespace, key }] }
          : { checks: [check], puts: [{ namespace, key, value }] };
      try {
        return await this.commit(b, signal);
      } catch (err) {
        if (!(err instanceof ProtocolError && err.code === Code.Conflict))
          throw err;
      }
    }
    throw new ProtocolError(Code.Conflict, "update kept conflicting");
  }

  /**
   * Derives one Event from parent (an accepted Event in a configured scope),
   * committing the batch's KV writes atomically with it.
   */
  async accept(a: Accept, signal?: AbortSignal): Promise<EventAcceptResult> {
    const { puts, ...rest } = batchFields(a);
    // event.accept calls its puts "records".
    const params = {
      scope_id: a.scopeId,
      parent: a.parent,
      event: a.event,
      ...rest,
    };
    return this.call(
      "event.accept",
      puts === undefined ? params : { ...params, records: puts },
      EventAcceptResult,
      signal,
    );
  }

  /**
   * Hands a delivery (a verified webhook's body) to the source registered
   * as name. The host calls the source's push with it and answers once its
   * Events are durably accepted: added[i] is false for an Event it already
   * had, such as a sender's retry.
   */
  async deliver(
    name: string,
    delivery: DeliveryInput,
    signal?: AbortSignal,
  ): Promise<{ accepted: AcceptedEvent[]; added: boolean[] }> {
    const out = await this.call(
      "ingress.deliver",
      {
        name,
        delivery: {
          id: delivery.id,
          received_at: delivery.receivedAt ?? new Date().toISOString(),
          ...(delivery.contentType
            ? { content_type: delivery.contentType }
            : {}),
          ...(delivery.body === undefined
            ? {}
            : { body: base64(toBytes(delivery.body)) }),
        },
      },
      IngressDeliverResult,
      signal,
    );
    return { accepted: out.accepted ?? [], added: out.added ?? [] };
  }

  /**
   * A page of accepted Events of the configured scopes, in sequence order:
   * those after a sequence, or those a query selects. It is short of its
   * limit only at the end of the log. The host reads a query's Events from
   * its indexes, so ask for a type, scopes or a key here rather than
   * filtering the log: the cost then follows the Events selected.
   */
  async events(
    query: EventsQuery,
    signal?: AbortSignal,
  ): Promise<AcceptedEvent[]>;
  async events(
    after?: number,
    limit?: number,
    signal?: AbortSignal,
  ): Promise<AcceptedEvent[]>;
  async events(
    from: number | EventsQuery = 0,
    limitOrSignal?: number | AbortSignal,
    signal?: AbortSignal,
  ): Promise<AcceptedEvent[]> {
    if (typeof from === "number") {
      const limit = typeof limitOrSignal === "number" ? limitOrSignal : 0;
      return this.#eventsUpTo("state.events", {}, from, limit, signal);
    }
    const stop = typeof limitOrSignal === "object" ? limitOrSignal : signal;
    const { type, source, scopes, correlation: key } = from;
    const want =
      from.limit !== undefined && from.limit > 0
        ? Math.min(from.limit, maxEventsPage)
        : maxEventsPage;
    const selected: AcceptedEvent[] = [];
    let after = from.after ?? 0;
    let limit = want;
    for (;;) {
      const { events, next } = await this.#eventsPage(
        "state.events",
        {
          ...(after > 0 ? { after } : {}),
          limit,
          ...(type ? { type } : {}),
          ...(source ? { source } : {}),
          ...(scopes ? { scopes } : {}),
          ...(key ? { correlation: key } : {}),
        },
        stop,
      );
      for (const e of events) {
        after = e.sequence;
        if (
          (!type || e.event.type === type) &&
          (!source || e.event.source === source) &&
          (!scopes || scopes.includes(e.scope_id ?? "")) &&
          (!key ||
            (e.event.correlation_key?.source === key.source &&
              e.event.correlation_key.external_id === key.external_id))
        )
          selected.push(e);
        if (selected.length === want) return selected;
      }
      if (next === undefined && events.length < limit) return selected;
      // A host that predates pages may predate a filter too, which it ignores
      // and sends every Event: what it was asked for may be further on.
      limit = next === undefined ? maxEventsPage : want - selected.length;
    }
  }

  /**
   * The Events `select` names after a sequence, up to limit of them: short of
   * it only at the end, however large they are.
   */
  async #eventsUpTo(
    method: string,
    select: StateParams,
    after: number,
    limit: number,
    signal?: AbortSignal,
  ): Promise<AcceptedEvent[]> {
    const want = limit > 0 ? Math.min(limit, maxEventsPage) : maxEventsPage;
    const all: AcceptedEvent[] = [];
    for (;;) {
      const { events, next } = await this.#eventsPage(
        method,
        {
          ...select,
          ...(after > 0 ? { after } : {}),
          limit: want - all.length,
        },
        signal,
      );
      for (const e of events) all.push(e);
      if (next === undefined || all.length >= want) return all;
      after = next;
    }
  }

  /**
   * One page of Events, with where the next starts when there may be more. A
   * host that predates pages answers an array and no next, so a full page of
   * its has more after it too.
   */
  async #eventsPage(
    method: string,
    params: StateParams,
    signal?: AbortSignal,
  ): Promise<{ events: AcceptedEvent[]; next: number | undefined }> {
    const out = await this.#page(
      method,
      params,
      EventsPage,
      t.array(AcceptedEvent),
      signal,
    );
    if (Array.isArray(out)) return { events: out, next: undefined };
    if (out.next !== undefined && out.next <= (params.after ?? 0))
      throw new Error(`${method}: the host's pages don't advance`);
    return { events: out.events ?? [], next: out.next };
  }

  /** Asks for a page of a state read: a page, or an older host's array. */
  async #page<P, R>(
    method: string,
    params: StateParams,
    page: Type<P>,
    rows: Type<R[]>,
    signal?: AbortSignal,
  ): Promise<P | R[]> {
    const out = await this.call(
      method,
      { ...params, paged: true },
      t.any(),
      signal,
    );
    if (out === null) return [];
    if (Array.isArray(out) ? matches(rows, out) : matches(page, out))
      return out as P | R[];
    throw new ProtocolError(Code.Invalid, `malformed ${method} result`);
  }

  /**
   * One Work's accepted Events of the configured scopes after a sequence:
   * those naming it and those routed to it. The host reads them from its
   * index, so the cost follows the Work's own Events, not the whole log.
   */
  async workEvents(
    workId: string,
    after = 0,
    limit = 0,
    signal?: AbortSignal,
  ): Promise<AcceptedEvent[]> {
    if (workId === "") return [];
    return this.#eventsUpTo(
      "state.work_events",
      { id: workId },
      after,
      limit,
      signal,
    );
  }

  /** Work of the configured scopes (one scope when scopeId is set). */
  async works(scopeId = "", signal?: AbortSignal): Promise<Work[]> {
    return this.queryWorks(scopeId === "" ? {} : { scopeId }, signal);
  }

  /**
   * The Work a query selects, of the configured scopes and the extension's
   * own kinds, in its order (by creation unless `order` says otherwise),
   * at most `limit` (all when unset). The host reads them through its
   * indexes a page at a time, so the cost follows the Work selected, not
   * every Work ever made: ask for live Work with `states`, or for Work
   * changed since a time with `updatedSince`.
   */
  async queryWorks(query: WorksQuery, signal?: AbortSignal): Promise<Work[]> {
    const order = query.order ?? "created";
    const all: Work[] = [];
    let cursor: WorkCursor | undefined;
    for (;;) {
      const page =
        query.limit !== undefined && query.limit > 0
          ? Math.min(MaxWorksPage, query.limit - all.length)
          : MaxWorksPage;
      const params = {
        ...(query.scopeId ? { scope_id: query.scopeId } : {}),
        ...(query.states?.length ? { states: query.states } : {}),
        ...(query.kind ? { kind: query.kind } : {}),
        ...(query.parentId ? { parent_id: query.parentId } : {}),
        ...(query.sources?.length ? { sources: query.sources } : {}),
        ...(query.executor ? { executor: query.executor } : {}),
        ...(query.updatedSince ? { updated_since: query.updatedSince } : {}),
        ...(query.keyPrefix ? { key_prefix: query.keyPrefix } : {}),
        ...(query.order ? { order: query.order } : {}),
        ...(cursor ? { cursor } : {}),
        limit: page,
      };
      const out = await this.#page(
        "state.works",
        params,
        WorksPage,
        t.array(Work),
        signal,
      );
      const got = Array.isArray(out) ? out : (out.works ?? []);
      const next = Array.isArray(out) ? undefined : out.next;
      // A host that predates keyPrefix ignores it and sends more.
      const wanted = got.filter((w) => ownsUnder(w, query.keyPrefix));
      // A host that predates the query answers every Work in one page.
      if (got.length > page) return wanted;
      for (const w of wanted) all.push(w);
      if (
        query.limit !== undefined &&
        query.limit > 0 &&
        all.length >= query.limit
      )
        return all;
      if (next !== undefined) {
        if (next.id === cursor?.id && next.at === cursor.at)
          throw new Error("state.works: the host's pages don't advance");
        cursor = next;
        continue;
      }
      // The end, but for a host that predates the marker, which may have more
      // after a full page.
      const last = got[got.length - 1];
      if (got.length < page || last === undefined) return all;
      cursor = {
        at: order.endsWith("updated") ? last.updated_at : last.created_at,
        id: last.id,
      };
    }
  }

  /**
   * The input routed to a Work that no attempt of it has read yet, oldest
   * first. Ready Work with none has read everything routed to it; ready
   * Work with some is about to start on it.
   */
  async pending(workId: string, signal?: AbortSignal): Promise<PendingInput[]> {
    return (
      (await this.call(
        "state.pending",
        { id: workId },
        t.nullable(t.array(PendingInput)),
        signal,
      )) ?? []
    );
  }

  /**
   * What the runtime will do about a Work's latest failed attempt, null when
   * its latest attempt didn't fail.
   */
  async retry(
    workId: string,
    signal?: AbortSignal,
  ): Promise<RetryStatus | null> {
    return this.call(
      "state.retry",
      { id: workId },
      t.nullable(RetryStatus),
      signal,
    );
  }

  /**
   * What keeps a Work from starting though it has input, such as its account
   * being at its usage limit; null when nothing holds it.
   */
  async hold(workId: string, signal?: AbortSignal): Promise<HoldStatus | null> {
    return this.call(
      "state.hold",
      { id: workId },
      t.nullable(HoldStatus),
      signal,
    );
  }

  /**
   * Why the host hasn't started a Work that is ready though nothing holds it,
   * such as a limit with no room; null when nothing is known to keep it back.
   */
  async startDelay(
    workId: string,
    signal?: AbortSignal,
  ): Promise<StartDelay | null> {
    return this.call(
      "state.start_delay",
      { id: workId },
      t.nullable(StartDelay),
      signal,
    );
  }

  /**
   * Resolves secret names bound to the extension's entry in a scope. To
   * check a webhook delivery, use deliverySecrets.
   */
  async secrets(
    scopeId: string,
    names: string[],
    signal?: AbortSignal,
  ): Promise<Record<string, string>> {
    const out = await this.call(
      "secret.resolve",
      { scope_id: scopeId, names },
      SecretResolveResult,
      signal,
    );
    return out.values ?? {};
  }

  /**
   * Resolves secret names of a connection an entry or binding in the scope
   * names, such as an operation's authority.connection.
   */
  async connectionSecrets(
    scopeId: string,
    connection: string,
    names: string[],
    signal?: AbortSignal,
  ): Promise<Record<string, string>> {
    const out = await this.call(
      "secret.resolve",
      { scope_id: scopeId, connection, names },
      SecretResolveResult,
      signal,
    );
    return out.values ?? {};
  }

  /**
   * Resolves the secrets a webhook delivery's signature or token is checked
   * against, by name: the entry's own in the scope, or with a connection
   * that connection's. The host may answer with what it resolved up to a
   * minute ago, since anyone can send a delivery and each would otherwise
   * cost a keychain lookup or a command. A credential the handler goes on to
   * use is resolved with secrets or connectionSecrets.
   */
  async deliverySecrets(
    scopeId: string,
    names: string[],
    connection?: string,
    signal?: AbortSignal,
  ): Promise<Record<string, string>> {
    const out = await this.call(
      "secret.resolve",
      {
        scope_id: scopeId,
        ...(connection ? { connection } : {}),
        delivery: true,
        names,
      },
      SecretResolveResult,
      signal,
    );
    return out.values ?? {};
  }

  /**
   * Resolves secret names a binding in the scope selects, when the
   * binding's executor is one of the extension's own: the values each of
   * its runs is given, for a doctor check that the binding's credential
   * works. The host refuses any other binding or name.
   */
  async bindingSecrets(
    scopeId: string,
    binding: string,
    names: string[],
    signal?: AbortSignal,
  ): Promise<Record<string, string>> {
    const out = await this.call(
      "secret.resolve",
      { scope_id: scopeId, binding, names },
      SecretResolveResult,
      signal,
    );
    return out.values ?? {};
  }

  /**
   * Reports the secrets a binding in the scope selects for its runs, with
   * the named grants it offers applied, that don't resolve now, when one of
   * the extension's own route handlers serves a route of the scope that
   * binds it: names and safe codes only, never values. The host refuses any
   * other binding, or a grant the binding doesn't offer.
   */
  async unresolvedBindingSecrets(
    scopeId: string,
    binding: string,
    grants: string[] = [],
    signal?: AbortSignal,
  ): Promise<UnresolvedSecret[]> {
    const out = await this.call(
      "secret.unresolved",
      { scope_id: scopeId, binding, grants },
      SecretUnresolvedResult,
      signal,
    );
    return out.secrets ?? [];
  }

  /**
   * Stores or replaces a secret the extension keeps for itself in the
   * daemon's secret store (extension.KeptSecrets), for an extension that
   * declares sign-ins. A name somebody else stored is refused as conflict.
   */
  async keepSecret(
    name: string,
    value: string,
    signal?: AbortSignal,
  ): Promise<void> {
    await this.#call("secret.keep", { name, value }, signal);
  }

  /** Reads one as it is now, undefined for one the extension doesn't keep. */
  async keptSecret(
    name: string,
    signal?: AbortSignal,
  ): Promise<string | undefined> {
    try {
      const out = await this.call(
        "secret.kept",
        { name },
        SecretKeptResult,
        signal,
      );
      return out.value;
    } catch (err) {
      if (err instanceof ProtocolError && err.code === Code.NotFound)
        return undefined;
      throw err;
    }
  }

  /** Removes one from the store. Dropping one that isn't kept succeeds. */
  async dropSecret(name: string, signal?: AbortSignal): Promise<void> {
    await this.#call("secret.drop", { name }, signal);
  }

  /** Writes an immutable artifact in chunks, each acknowledged before the next. */
  async artifact(
    mediaType: string,
    data: Value,
    signal?: AbortSignal,
  ): Promise<ArtifactRef> {
    const bytes = toBytes(data);
    const { writer } = await this.call(
      "artifact.create",
      { media_type: mediaType },
      ArtifactCreateResult,
      signal,
    );
    try {
      for (let at = 0; at < bytes.length; at += MaxChunkBytes) {
        await this.call(
          "artifact.write",
          { writer, chunk: base64(bytes.subarray(at, at + MaxChunkBytes)) },
          Empty,
          signal,
        );
      }
    } catch (err) {
      // Not under signal: a cancelled write must still release the writer.
      await this.call("artifact.abort", { writer }, Empty).catch(() => {});
      throw err;
    }
    return this.call("artifact.commit", { writer }, ArtifactRef, signal);
  }

  /**
   * Reads committed content the host lets the extension read: a file a
   * toolbelt call it is serving names (its input's `file`), only while it
   * serves that call. It yields chunks of at most MaxChunkBytes; the host
   * checks the content against its digest as it serves the last, so only a
   * read to the end proves it. Any other content is refused (Unauthorized).
   */
  async *readArtifact(
    ref: ArtifactRef | ToolbeltFile,
    signal?: AbortSignal,
  ): AsyncGenerator<Uint8Array> {
    const artifact: ArtifactRef = {
      id: ref.id,
      size: ref.size,
      ...(ref.media_type !== undefined ? { media_type: ref.media_type } : {}),
      ...(ref.sha256 !== undefined ? { sha256: ref.sha256 } : {}),
    };
    for (let offset = 0; ;) {
      const out = await this.call(
        "artifact.read",
        { artifact, offset, length: MaxChunkBytes },
        ArtifactReadResult,
        signal,
      );
      const chunk = new Uint8Array(Buffer.from(out.chunk, "base64"));
      if (chunk.length === 0 && !out.eof)
        throw new ProtocolError(Code.Invalid, "artifact.read made no progress");
      offset += chunk.length;
      if (chunk.length > 0) yield chunk;
      if (out.eof) return;
    }
  }

  /** Reads the whole of a file a call names (readArtifact), into memory. */
  async readFile(
    file: ArtifactRef | ToolbeltFile,
    signal?: AbortSignal,
  ): Promise<Uint8Array> {
    const chunks: Uint8Array[] = [];
    for await (const chunk of this.readArtifact(file, signal))
      chunks.push(chunk);
    return new Uint8Array(Buffer.concat(chunks));
  }

  /** Sets the progress line of a Work's active Wait ("" clears it). */
  async waitProgress(
    workId: string,
    progress: string,
    signal?: AbortSignal,
  ): Promise<void> {
    await this.call(
      "wait.progress",
      { work_id: workId, progress },
      Empty,
      signal,
    );
  }

  /**
   * Records a named telemetry event in the host's telemetry events log,
   * which every telemetry sink receives (telemetry.capture; it needs the
   * telemetry.capture permission). scopeId is one of the extension's
   * configured scopes, or absent for an event about the machine, and goes
   * there rather than in properties; at (RFC 3339) defaults to the host's
   * now. The host refuses a name over 128 bytes or with a newline, and
   * properties over 64 KiB as JSON.
   */
  async capture(
    e: {
      scopeId?: string;
      name: string;
      at?: string;
      properties?: Record<string, unknown>;
    },
    signal?: AbortSignal,
  ): Promise<void> {
    await this.call(
      "telemetry.capture",
      {
        ...(e.scopeId ? { scope_id: e.scopeId } : {}),
        name: e.name,
        ...(e.at === undefined ? {} : { at: e.at }),
        ...(e.properties === undefined ? {} : { properties: e.properties }),
      },
      Empty,
      signal,
    );
  }

  // The host's config service (config.*; it needs the config.read
  // permission). The host keeps config text behind handles and answers only
  // copies with every secret_refs value "[redacted]", so an extension builds
  // a candidate by editing a handle and never holds reference text. Nothing
  // here applies a configuration: only the operator does that.

  /**
   * Reads the configuration now (config.base): its generation and hash, a
   * handle on its file text, the text redacted, and the IDs of the scopes
   * from included folders, whose text is in other files.
   */
  async configBase(signal?: AbortSignal): Promise<ConfigBaseResult> {
    return this.call("config.base", {}, ConfigBaseResult, signal);
  }

  /**
   * Makes one RFC 6902 edit to the text behind handle (config.edit): op is
   * add, replace or remove at a JSON pointer, and value (any JSON value, at
   * most 64 KiB) is for add and replace. It answers the new candidate's
   * handle, its text redacted and the value the edit replaced, redacted
   * (undefined for an insert). The host refuses a pointer that doesn't
   * start with "/" or is over 512 bytes as invalid, and a handle it no
   * longer holds as not_found: read the base again.
   */
  async configEdit(
    handle: string,
    op: "add" | "replace" | "remove",
    pointer: string,
    value?: unknown,
    signal?: AbortSignal,
  ): Promise<ConfigEditResult> {
    return this.call(
      "config.edit",
      { handle, op, pointer, ...(value === undefined ? {} : { value }) },
      ConfigEditResult,
      signal,
    );
  }

  /**
   * Validates the text behind handle as POST /config/validate would,
   * changing nothing (config.validate): its hash when it is valid, its
   * diagnostics when not. A folder the active config doesn't have isn't
   * read: an admin's apply reads and checks it.
   */
  async configValidate(
    handle: string,
    signal?: AbortSignal,
  ): Promise<ConfigValidateResult> {
    return this.call(
      "config.validate",
      { handle },
      ConfigValidateResult,
      signal,
    );
  }

  /**
   * Traces one of a scope's named samples against the text behind handle,
   * writing nothing (config.trace); with no sample it lists the scope's
   * samples. A trace that can't run answers error, a fixed reason.
   */
  async configTrace(
    handle: string,
    scope: string,
    sample?: string,
    signal?: AbortSignal,
  ): Promise<ConfigTraceResult> {
    return this.call(
      "config.trace",
      { handle, scope, ...(sample ? { sample } : {}) },
      ConfigTraceResult,
      signal,
    );
  }

  // Timers, cancellation and start holds.

  /**
   * Arms (or re-arms) a recurring timer of one of the extension's
   * recurrence kinds in scopeId (timer.arm): the host fires it at
   * timer.fire_at, asks the kind's recurrence for the occurrence and the
   * next timer, and commits both with the firing. Its Event must be of the
   * extension's own families, sourced in its namespace. expected guards a
   * re-arm: 0 for a new timer, else the revision it replaces. spec is any
   * JSON value, handed back to the recurrence on every firing.
   */
  async armTimer(
    scopeId: string,
    timer: Timer,
    o: { kind: string; spec?: unknown; expected?: number },
    signal?: AbortSignal,
  ): Promise<void> {
    await this.call(
      "timer.arm",
      {
        scope_id: scopeId,
        timer,
        expected: o.expected ?? 0,
        kind: o.kind,
        spec: o.spec ?? null,
      },
      Empty,
      signal,
    );
  }

  /** Cancels one of the extension's timers, guarded by expected (timer.cancel); an absent one is a no-op. */
  async cancelTimer(
    id: string,
    expected = 0,
    signal?: AbortSignal,
  ): Promise<void> {
    await this.call("timer.cancel", { id, expected }, Empty, signal);
  }

  /**
   * Cancels Work of one of the extension's own kinds (work.cancel),
   * guarded by expected (its revision, 0 for any) and idempotent per key.
   * It answers the ID of the cancellation's Event.
   */
  async cancelWork(
    workId: string,
    o: { reason: string; key: string; expected?: number },
    signal?: AbortSignal,
  ): Promise<string> {
    const out = await this.call(
      "work.cancel",
      {
        work_id: workId,
        expected: o.expected ?? 0,
        reason: o.reason,
        key: o.key,
      },
      WorkCancelResult,
      signal,
    );
    return out.event_id;
  }

  /**
   * Settles the hold the extension's start gate placed on a Work
   * (work.settle_hold; it needs the work.start_gate permission): admit lets
   * its next start through once, otherwise the Work is cancelled. reason
   * goes in its history and key makes it idempotent. It answers the ID of
   * the Event that records the settlement.
   */
  async settleHold(
    workId: string,
    o: { admit: boolean; reason?: string; key: string },
    signal?: AbortSignal,
  ): Promise<string> {
    const out = await this.call(
      "work.settle_hold",
      {
        work_id: workId,
        admit: o.admit,
        ...(o.reason ? { reason: o.reason } : {}),
        key: o.key,
      },
      WorkSettleHoldResult,
      signal,
    );
    return out.event_id;
  }

  // Reading across extensions.

  /** One attempt of a Work in the extension's scopes or of its own kinds (state.execution). */
  async execution(id: string, signal?: AbortSignal): Promise<Execution> {
    return this.call("state.execution", { id }, Execution, signal);
  }

  /** The Event with a delivery identity, from the host's index (state.delivery); one outside the extension's scopes is not found. */
  async eventByDelivery(
    source: string,
    deliveryId: string,
    signal?: AbortSignal,
  ): Promise<AcceptedEvent> {
    return this.call(
      "state.delivery",
      { source, delivery_id: deliveryId },
      AcceptedEvent,
      signal,
    );
  }

  /**
   * Renders an input Event for an agent's prompt through the extension
   * that owns its family (event.render_owned), as an executor building a
   * prompt does; undefined leaves it to the caller's own rendering.
   */
  async renderOwned(
    event: Event,
    signal?: AbortSignal,
  ): Promise<string | undefined> {
    const out = await this.call(
      "event.render_owned",
      { event },
      EventRenderResult,
      signal,
    );
    return out.ok ? (out.text ?? "") : undefined;
  }

  /**
   * Resolves a named wait target of kind in one of the extension's scopes
   * ("job" for a `job:<name>` condition) through the extensions that
   * resolve that kind (wait.target): the correlation key and Event types
   * that end it, or undefined when none has it.
   */
  async waitTarget(
    scopeId: string,
    kind: string,
    name: string,
    signal?: AbortSignal,
  ): Promise<
    | { key: Infer<typeof TargetResolveResult>["key"]; types: string[] }
    | undefined
  > {
    const out = await this.call(
      "wait.target",
      { scope_id: scopeId, kind, name },
      TargetResolveResult,
      signal,
    );
    return out.ok ? { key: out.key, types: out.types ?? [] } : undefined;
  }

  /**
   * Answers whether scope from, one of the extension's, may read ("read",
   * authorization.read_scopes) or file in ("file",
   * authorization.file_scopes) scope to under the operator's configuration
   * (scope.authorize): undefined when it may, else the reason it may not
   * and how the operator would allow it.
   */
  async authorize(
    kind: "read" | "file",
    from: string,
    to: string,
    signal?: AbortSignal,
  ): Promise<string | undefined> {
    const out = await this.call(
      "scope.authorize",
      { kind, from, to },
      ScopeAuthorizeResult,
      signal,
    );
    return out.allowed ? undefined : (out.reason ?? "not allowed");
  }

  // Actions for a person on the extension's own surface (it needs the
  // action.submit permission).

  /**
   * Invokes an action for a person the extension identified on its own
   * surface (action.submit), such as answering an approval request from a
   * button they pressed. The provider sees the caller as {kind: the
   * extension's name, id: caller}; an empty provider is the one offering
   * the action on the target, and key makes it idempotent. A refusal is
   * the provider's OperationError.
   */
  async act(
    r: {
      scopeId: string;
      workId?: string;
      provider?: string;
      action: string;
      input?: string;
      caller: string;
      key: string;
    },
    signal?: AbortSignal,
  ): Promise<Infer<typeof ActionSubmitResult>> {
    return this.call(
      "action.submit",
      {
        scope_id: r.scopeId,
        ...(r.workId ? { work_id: r.workId } : {}),
        ...(r.provider ? { provider: r.provider } : {}),
        action: r.action,
        ...(r.input ? { input: r.input } : {}),
        caller: r.caller,
        key: r.key,
      },
      ActionSubmitResult,
      signal,
    );
  }

  /** What every provider offers now on a scope, or on Work in it (action.list), for act to take. */
  async actions(
    scopeId: string,
    workId = "",
    signal?: AbortSignal,
  ): Promise<ActionOffer[]> {
    const out = await this.call(
      "action.list",
      { scope_id: scopeId, ...(workId ? { work_id: workId } : {}) },
      ActionListResult,
      signal,
    );
    return out.actions ?? [];
  }

  /** The requests every provider reports on Work in a scope, open and settled, with who may answer each (request.list). */
  async requests(
    scopeId: string,
    workId: string,
    signal?: AbortSignal,
  ): Promise<RequestOffer[]> {
    const out = await this.call(
      "request.list",
      { scope_id: scopeId, work_id: workId },
      RequestListResult,
      signal,
    );
    return out.requests ?? [];
  }

  // Setup probes (they need the probes permission).

  /** The setup probes the host, its extensions and its executors offer, by full name (probe.list). */
  async probes(signal?: AbortSignal): Promise<ProbeInfo[]> {
    const out = await this.call("probe.list", {}, ProbeListResult, signal);
    return out.probes ?? [];
  }

  /**
   * Runs one setup probe (probe.run), for a session in scopeId when given,
   * which a probe that reads through a connection needs. A probe that ran
   * and failed answers its reason in error.
   */
  async probe(
    name: string,
    args: Record<string, string> = {},
    scopeId = "",
    signal?: AbortSignal,
  ): Promise<Infer<typeof ProbeRunResult>> {
    return this.call(
      "probe.run",
      {
        name,
        ...(Object.keys(args).length > 0 ? { args } : {}),
        ...(scopeId ? { scope_id: scopeId } : {}),
      },
      ProbeRunResult,
      signal,
    );
  }

  /**
   * Plans a launch of one of the extension's own processes for its entry
   * in scope, in the sandbox that entry names (an entry type declared with
   * a sandbox; sandbox.entry_plan): the host plans it with the entry's
   * provider and policy and makes the directory it runs in. Run plan.argv
   * with plan.env in dir and nothing else; any error means nothing may run.
   */
  async entrySandbox(
    scope: string,
    entry: string,
    needs: SandboxNeeds,
    launch: SandboxLaunch,
    signal?: AbortSignal,
  ): Promise<{ plan: SandboxPlan; dir: string }> {
    return this.call(
      "sandbox.entry_plan",
      { scope, entry, needs, launch },
      EntrySandboxResult,
      signal,
    );
  }
}

function entry(e: {
  key: string;
  value: string | null;
  version: string;
}): Entry {
  return {
    key: e.key,
    value:
      e.value === null
        ? new Uint8Array()
        : new Uint8Array(Buffer.from(e.value, "base64")),
    version: e.version,
  };
}

function batchFields(b: Batch): {
  checks?: KVCheck[];
  puts?: { namespace: string; key: string; value: string }[];
  deletes?: KVDelete[];
} {
  return {
    ...(b.checks?.length ? { checks: b.checks } : {}),
    ...(b.puts?.length
      ? {
          puts: b.puts.map((p) => ({
            namespace: p.namespace,
            key: p.key,
            value: base64(toBytes(p.value)),
          })),
        }
      : {}),
    ...(b.deletes?.length ? { deletes: b.deletes } : {}),
  };
}

export function toBytes(v: Value): Uint8Array {
  return typeof v === "string" ? new TextEncoder().encode(v) : v;
}

export function base64(b: Uint8Array): string {
  return Buffer.from(b.buffer, b.byteOffset, b.byteLength).toString("base64");
}

/** Decodes a KV value as UTF-8 text. */
export function text(v: Uint8Array): string {
  return new TextDecoder().decode(v);
}
