// clerk: configuration candidates and a setup flow in TypeScript.
//
// - The clerk route opens a clerk.change Work for each change request the
//   operator's config routes to it (an issue, a message), keyed by the
//   request, and delivers what follows to it.
// - An agent working a clerk.change Work proposes edits to the
//   configuration with clerk.propose: an op (add, replace or remove), a
//   JSON pointer, a value and why. clerk makes each edit through the
//   host's config service, which keeps the text behind handles and hands
//   the extension only redacted copies, so it never holds a secret
//   reference.
// - The scope's clerk entry lists the pointers its operator approves in
//   advance (approve). A change at or under one is approved; any other
//   stays proposed, for the operator to make by hand.
// - The Work's config candidate (config.candidate) lists every change,
//   with its before and after, and, once one is approved, a handle on the
//   text with every approved change made, built on the configuration now
//   and validated by the host. Only the operator applies it.
// - `open-conduit init clerk` asks for a scope ID and what to approve in
//   advance, and answers the scope with its clerk entry.
//
// sloppy is the negative control: it proposes a pointer without its
// leading "/", which the host's config service refuses.

import {
  type Candidate,
  type CandidateChange,
  ChangeState,
  type Host,
  OperationError,
  SetupNoInput,
  SetupUsageError,
  extension,
  t,
  text,
} from "@open-conduit/sdk";

export const kind = "clerk.change";

/** A scope's clerk entry: the pointers its operator approves in advance. */
const ClerkConfig = t.object({
  approve: t.optional(
    t.array(
      t.string({
        description:
          "A JSON pointer into the config, such as /scopes/team/name: a change at or under it is approved.",
      }),
    ),
  ),
});

/** One proposed change, as clerk keeps it. */
interface Change {
  id: string;
  op: "add" | "replace" | "remove";
  pointer: string;
  value?: unknown;
  why: string;
  scope: string;
}

/** The KV namespace the changes are kept in, under work/<id>. */
const ns = "clerk";

export interface Options {
  /** The negative control: pointers proposed without their leading "/". */
  sloppy?: boolean;
  /** The package's command (default ["clerk-extension"]). */
  command?: string[];
}

/** Whether pointer is p or under it. */
function under(pointer: string, p: string): boolean {
  return pointer === p || pointer.startsWith(p.endsWith("/") ? p : p + "/");
}

async function changesOf(host: Host, work: string): Promise<Change[]> {
  const e = await host.get(ns, `work/${work}`);
  return e === undefined ? [] : (JSON.parse(text(e.value)) as Change[]);
}

/** The setup flow's arguments: --scope ID and --approve POINTER, each once or more. */
function parseArgs(args: string[]): { scope?: string; approve: string[] } {
  const out: { scope?: string; approve: string[] } = { approve: [] };
  for (let i = 0; i < args.length; i++) {
    const a = args[i]!;
    const v = args[i + 1];
    if ((a === "--scope" || a === "--approve") && v !== undefined) {
      if (a === "--scope") out.scope = v;
      else if (v.startsWith("/")) out.approve.push(v);
      else throw new SetupUsageError("--approve takes a JSON pointer");
      i++;
      continue;
    }
    throw new SetupUsageError(`unknown argument ${a}`);
  }
  return out;
}

const scopeID = /^[a-z][a-z0-9-]{0,62}$/;

export function build(o: Options = {}) {
  // Rebuilt on every configuration generation.
  let approved = new Map<string, string[]>();

  return extension("clerk", {
    version: "0.1.0",
    summary:
      "Example TypeScript extension: Work that proposes configuration for the operator to review and apply.",
    ...(o.command === undefined ? {} : { command: o.command }),
  })
    .entryType("clerk", {
      config: ClerkConfig,
      configure: (entries) => {
        approved = new Map(
          entries.map((e) => [e.scopeId, e.config.approve ?? []]),
        );
      },
    })
    .schema("clerk.change", 1)
    .workKind(kind)
    .route("clerk", {
      match: ({ event, work }) => {
        if (work) return { match: true, reason: "more on the request" };
        const key = event.event.correlation_key;
        if (key === undefined) return { match: false, reason: "no request" };
        return {
          match: true,
          create_id: `${key.source}/${key.external_id}`,
          kind,
          attach_keys: [key],
          display: { title: `Configuration asked for by ${event.event.type}` },
          context: {
            schema: "clerk.change.v1",
            data: { request: event.event.type },
          },
          reason: "a change request",
        };
      },
    })
    .operation("clerk.propose", {
      input: t.object({
        op: t.string({ description: "add, replace or remove." }),
        pointer: t.string({
          description:
            "Where in the config, as a JSON pointer, such as /scopes/team/name.",
        }),
        value: t.optional(
          t.any({ description: "The new value, for add and replace." }),
        ),
        why: t.string({
          description: "Why, in a sentence the operator reads.",
        }),
      }),
      summary: "Proposes one change to the configuration for the operator.",
      guidance:
        "Call `clerk.propose` for each change to the configuration this Work needs. Nothing changes until the operator applies it.",
      handler: async ({ op, pointer, value, why }, { host, authority }) => {
        if (op !== "add" && op !== "replace" && op !== "remove")
          throw new OperationError("bad_op", "op is add, replace or remove");
        if (why.trim() === "") throw new OperationError("no_reason", "say why");
        const p = o.sloppy ? pointer.replace(/^\//, "") : pointer;
        // The host checks the edit applies to the configuration now, and
        // answers the value it replaces, redacted.
        const base = await host.configBase();
        const edit = await host.configEdit(base.handle, op, p, value);
        let id = "";
        await host.update(ns, `work/${authority.work_id}`, (old) => {
          const changes: Change[] =
            old === undefined ? [] : (JSON.parse(text(old)) as Change[]);
          id = `c${changes.length + 1}`;
          changes.push({
            id,
            op,
            pointer: p,
            ...(value === undefined ? {} : { value }),
            why,
            scope: authority.scope_id,
          });
          return JSON.stringify(changes);
        });
        const state = (approved.get(authority.scope_id) ?? []).some((a) =>
          under(p, a),
        )
          ? ChangeState.Approved
          : ChangeState.Proposed;
        return { id, state, before: edit.before ?? null };
      },
    })
    .configCandidate(async (work, { host }) => {
      const changes = await changesOf(host, work.id);
      if (changes.length === 0) return undefined;
      // Built on the configuration now, each time it is asked, so the
      // handle is one the host holds and the base is current.
      const base = await host.configBase();
      let handle = base.handle;
      let any = false;
      const out: CandidateChange[] = [];
      for (const c of changes) {
        const state = (approved.get(c.scope) ?? []).some((a) =>
          under(c.pointer, a),
        )
          ? ChangeState.Approved
          : ChangeState.Proposed;
        const change: CandidateChange = {
          id: c.id,
          op: c.op,
          pointer: c.pointer,
          state,
          why: c.why,
          ...(c.value === undefined ? {} : { after: c.value }),
        };
        try {
          const e = await host.configEdit(
            state === ChangeState.Approved ? handle : base.handle,
            c.op,
            c.pointer,
            c.value,
          );
          if (e.before !== undefined) change.before = e.before;
          if (state === ChangeState.Approved) {
            handle = e.handle;
            any = true;
          }
        } catch (err) {
          // The configuration moved since it was proposed.
          change.problems = [
            err instanceof Error ? err.message : "no longer applies",
          ];
          change.state = ChangeState.Proposed;
        }
        out.push(change);
      }
      const c: Candidate = { baseGeneration: base.generation, changes: out };
      if (!any) return c;
      const v = await host.configValidate(handle);
      if (v.hash === undefined) {
        // An approved change makes the config invalid: nothing to apply.
        for (const d of v.diagnostics ?? [])
          for (const ch of out)
            if (ch.state === ChangeState.Approved && under(d.path, ch.pointer))
              (ch.problems ??= []).push(d.message);
        return c;
      }
      return { ...c, handle, hash: v.hash };
    })
    .setup({
      type: "clerk",
      summary: "Add a scope whose Work may propose configuration",
      usage: "[--scope ID] [--approve POINTER]...",
      flags: [
        {
          name: "scope",
          value: "ID",
          summary: "the ID of the scope this adds; left out, init asks for it",
        },
        {
          name: "approve",
          value: "POINTER",
          summary:
            "approve changes at or under this JSON pointer in advance; give it once for each",
        },
      ],
      run: async (args, host) => {
        const a = parseArgs(args);
        let scope = a.scope;
        if (scope === undefined) {
          try {
            scope = await host.prompt("Scope ID", { default: "clerk" });
          } catch (err) {
            if (!(err instanceof SetupNoInput)) throw err;
            scope = "clerk";
          }
        }
        if (!scopeID.test(scope))
          throw new SetupUsageError(
            "a scope ID is lower-case letters, digits and dashes",
          );
        let approve = a.approve;
        if (approve.length === 0) {
          const options = [
            "Nothing: every change waits for me",
            "The scope's name",
          ];
          let i = 0;
          try {
            i = await host.choose("Approve in advance", options);
          } catch (err) {
            if (!(err instanceof SetupNoInput)) throw err;
          }
          if (i === 1) approve = [`/scopes/${scope}/name`];
        }
        await host.print(
          approve.length === 0
            ? `Every change ${scope}'s Work proposes waits for you.`
            : `Approved in advance: ${approve.join(", ")}.`,
        );
        return {
          scope: {
            id: scope,
            name: scope,
            enabled: true,
            extensions: [
              {
                type: "clerk",
                name: "clerk",
                config: approve.length === 0 ? {} : { approve },
              },
            ],
          },
          summary: [
            `Scope ${scope} with a clerk entry${host.dryRun ? " (dry run)" : ""}.`,
          ],
          next: [
            `Route the Work that should propose configuration to kind ${kind}.`,
          ],
        };
      },
    });
}
