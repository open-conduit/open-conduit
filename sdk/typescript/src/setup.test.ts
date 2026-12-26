// Configuration candidates and setup flows, as protocol/sdk serves
// sdk.Extension's ConfigCandidate and Setups, and the host's config
// service, over the test host. The host's own rules (config.* needs
// config.read, an edit's bounds, a handle it no longer holds, a candidate
// naming a handle it never gave, setup callbacks outside their run) each
// have a negative control here: an extension that breaks the rule and is
// refused as the host refuses it.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Code, ProtocolError } from "./errors.ts";
import { extension } from "./extension.ts";
import { t } from "./schema.ts";
import {
  type Candidate,
  ChangeState,
  SetupNoInput,
  SetupUsageError,
} from "./setup.ts";
import { Redacted, configHash, testHost, testWork } from "./testing.ts";

function refusedWith(code: string) {
  return (err: unknown) => err instanceof ProtocolError && err.code === code;
}

const configText = JSON.stringify(
  {
    scopes: { s1: { name: "Team" } },
    connections: [
      { id: "prod", type: "acme", secret_refs: { token: "keyring:acme" } },
    ],
  },
  null,
  2,
);

/** Proposes renaming s1 on the calling Work, keeping the candidate in KV. */
function proposer(o: { handle?: string } = {}) {
  return extension("acme", { version: "0.1.0" })
    .operation("acme.rename", {
      input: t.object({ name: t.string() }),
      handler: async ({ name }, { host, authority }) => {
        const base = await host.configBase();
        const e = await host.configEdit(
          base.handle,
          "replace",
          "/scopes/s1/name",
          name,
        );
        const v = await host.configValidate(e.handle);
        const c: Candidate = {
          handle: o.handle ?? e.handle,
          baseGeneration: base.generation,
          hash: v.hash ?? "",
          changes: [
            {
              id: "c1",
              op: "replace",
              pointer: "/scopes/s1/name",
              state: ChangeState.Approved,
              why: "asked",
              before: e.before,
              after: name,
            },
          ],
        };
        await host.update("acme", authority.work_id, () => JSON.stringify(c));
        return { base: base.text, edited: e.text };
      },
    })
    .configCandidate(async (work, { host }) => {
      const e = await host.get("acme", work.id);
      return e === undefined
        ? undefined
        : (JSON.parse(new TextDecoder().decode(e.value)) as Candidate);
    });
}

test("a config candidate is declared with config.read and answers what a Work proposes", async () => {
  const ext = proposer();
  assert.equal(ext.manifest.provides.config_candidate, true);
  assert.deepEqual(ext.manifest.permissions, ["config.read"]);
  assert.throws(() => ext.configCandidate(() => undefined), /twice/);
  const h = await testHost(ext, {
    scopes: ["s1"],
    config: { text: configText, generation: "4" },
  });
  // Nothing proposed yet: no candidate.
  assert.equal(await h.configCandidate(testWork("sdktest-work")), undefined);

  const out = (await h.operation("acme.rename", { name: "Renamed" }))
    .output as { base: string; edited: string };
  // The extension only ever sees reference text redacted.
  assert.ok(!out.base.includes("keyring:acme"));
  assert.ok(out.base.includes(`"token": "${Redacted}"`));
  assert.ok(out.edited.includes('"Renamed"'));
  assert.ok(!out.edited.includes("keyring:acme"));

  const c = await h.configCandidate(testWork("sdktest-work"));
  assert.ok(c?.handle);
  assert.equal(c.baseGeneration, "4");
  assert.deepEqual(c.changes?.[0]?.before, "Team");
  // The operator is served the text behind the handle, reference and all.
  const text = h.configText(c.handle)!;
  assert.ok(text.includes("keyring:acme") && text.includes('"Renamed"'));
  assert.equal(c.hash, configHash(text));
  h.close();
});

test("a candidate naming a handle the host never gave is refused", async () => {
  const h = await testHost(proposer({ handle: "made-up" }), {
    scopes: ["s1"],
    config: { text: configText },
  });
  await h.operation("acme.rename", { name: "Renamed" });
  await assert.rejects(
    h.configCandidate(testWork("sdktest-work")),
    refusedWith(Code.NotFound),
  );
  h.close();
});

/** Makes one config.edit with the given op, pointer and value. */
function editor(permissions = ["config.read"]) {
  return extension("acme", { version: "0.1.0", permissions }).operation(
    "acme.edit",
    {
      input: t.object({
        handle: t.optional(t.string()),
        op: t.string(),
        pointer: t.string(),
        value: t.optional(t.any()),
      }),
      handler: async ({ handle, op, pointer, value }, { host }) => {
        const base = await host.configBase();
        const e = await host.configEdit(
          handle ?? base.handle,
          op as "add",
          pointer,
          value,
        );
        return { text: e.text, before: e.before ?? null };
      },
    },
  );
}

test("the config service edits as RFC 6902 does, redacting what it answers", async () => {
  const h = await testHost(editor(), {
    scopes: ["s1"],
    config: { text: configText },
  });
  const edit = async (input: Record<string, unknown>) =>
    (await h.operation("acme.edit", input)).output as {
      text: string;
      before: unknown;
    };
  // Adding into an array inserts, replacing nothing.
  let out = await edit({
    op: "add",
    pointer: "/connections/-",
    value: { id: "dev", type: "acme" },
  });
  assert.equal(out.before, null);
  assert.ok(out.text.includes('"dev"'));
  // A reference replaced answers its before redacted.
  out = await edit({
    op: "replace",
    pointer: "/connections/0/secret_refs/token",
    value: "keyring:other",
  });
  assert.equal(out.before, Redacted);
  assert.ok(!out.text.includes("keyring:other"));
  out = await edit({ op: "remove", pointer: "/scopes/s1/name" });
  assert.equal(out.before, "Team");
  h.close();
});

test("the config service refuses what the host refuses", async () => {
  const h = await testHost(editor(), {
    scopes: ["s1"],
    config: { text: configText },
  });
  const refused = async (input: Record<string, unknown>, code: string) =>
    assert.rejects(h.operation("acme.edit", input), refusedWith(code));
  await refused(
    { op: "replace", pointer: "scopes/s1/name", value: 1 },
    Code.Invalid,
  );
  await refused(
    { op: "replace", pointer: "/" + "x".repeat(512), value: 1 },
    Code.Invalid,
  );
  await refused({ op: "move", pointer: "/scopes", value: 1 }, Code.Invalid);
  await refused({ op: "add", pointer: "/scopes/s2" }, Code.Invalid);
  await refused(
    { op: "remove", pointer: "/scopes/s1", value: 1 },
    Code.Invalid,
  );
  await refused(
    { op: "replace", pointer: "/scopes/s2/name", value: "x" },
    Code.Invalid,
  );
  await refused(
    { op: "add", pointer: "/scopes/s2", value: "x".repeat(64 << 10) },
    Code.Invalid,
  );
  await refused(
    { handle: "gone", op: "replace", pointer: "/scopes/s1/name", value: "x" },
    Code.NotFound,
  );
  h.close();

  // Without the permission, the host's catalogue refuses config.*.
  const bare = await testHost(editor([]), {
    scopes: ["s1"],
    config: { text: configText },
  });
  await assert.rejects(
    bare.operation("acme.edit", { op: "remove", pointer: "/scopes" }),
    refusedWith(Code.Undeclared),
  );
  bare.close();
});

test("validate answers a hash or diagnostics, and trace the host's answer", async () => {
  const ext = extension("acme", {
    version: "0.1.0",
    permissions: ["config.read"],
  }).operation("acme.check", {
    input: t.object({}),
    handler: async (_, { host }) => {
      const base = await host.configBase();
      return {
        validate: await host.configValidate(base.handle),
        trace: await host.configTrace(base.handle, "s1"),
      };
    },
  });
  const h = await testHost(ext, {
    config: {
      text: configText,
      validate: (text) =>
        text.includes("Team")
          ? [{ path: "/scopes/s1/name", code: "taken", message: "taken" }]
          : [],
      trace: (_, scope) => ({ samples: [{ id: `${scope}-a`, title: "A" }] }),
    },
  });
  const out = (await h.operation("acme.check")).output as {
    validate: unknown;
    trace: unknown;
  };
  assert.deepEqual(out.validate, {
    diagnostics: [{ path: "/scopes/s1/name", code: "taken", message: "taken" }],
  });
  assert.deepEqual(out.trace, { samples: [{ id: "s1-a", title: "A" }] });
  h.close();
});

test("an extension without a config candidate, or without config.read, is never asked", async () => {
  let asked = 0;
  const plain = extension("acme", { version: "0.1.0" });
  const h = await testHost(plain);
  assert.equal(await h.configCandidate(testWork("sdktest-work")), undefined);
  h.close();
  // Declared, but with the permission taken away: the host never asks.
  const declared = extension("acme", { version: "0.1.0" }).configCandidate(
    () => {
      asked++;
      return { changes: [] };
    },
  );
  declared.manifest.permissions = [];
  const d = await testHost(declared);
  assert.equal(await d.configCandidate(testWork("sdktest-work")), undefined);
  assert.equal(asked, 0);
  d.close();
});

function setupFlow(o: { leak?: boolean } = {}) {
  return extension("acme", { version: "0.1.0" }).setup({
    type: "acme",
    summary: "Connect Acme",
    usage: "open-conduit init acme [--scope ID]",
    run: async (args, host) => {
      if (args.includes("--bad"))
        throw new SetupUsageError("unknown flag --bad");
      if (args.includes("--crash")) throw new Error("secret detail");
      if (args.includes("--region-prompt"))
        await host.prompt("Acme region?").catch((err: unknown) => {
          if (err instanceof SetupNoInput)
            throw new SetupNoInput("acme needs --region");
          throw err;
        });
      await host.print(`setting up in ${host.cwd}`);
      let scope = "acme";
      try {
        scope = await host.prompt("Scope ID?", { default: "acme" });
      } catch (err) {
        if (!(err instanceof SetupNoInput)) throw err;
      }
      const token = await host
        .prompt("Acme token?", { secret: true })
        .catch((err: unknown) => {
          if (err instanceof SetupNoInput) return "";
          throw err;
        });
      const tool = await host.lookPath("acme");
      if (tool !== undefined) await host.run(host.cwd, tool, ["login"]);
      const ref =
        token === "" ? "" : await host.storeSecret("acme_token", token);
      return {
        connections: [
          {
            id: "acme",
            type: "acme",
            ...(o.leak
              ? { config: { token } }
              : ref
                ? { secret_refs: { token: ref } }
                : {}),
          },
        ],
        scope: {
          id: scope,
          extensions: [{ type: "acme", connection: "acme" }],
        },
        summary: [`scope ${scope}`],
        next: ["open-conduit config apply"],
        ...(host.dryRun ? { summary: ["dry run"] } : {}),
      };
    },
  });
}

test("a setup flow is declared and drives the operator through its run", async () => {
  const ext = setupFlow();
  assert.deepEqual(ext.manifest.provides.setup, {
    type: "acme",
    summary: "Connect Acme",
    usage: "open-conduit init acme [--scope ID]",
  });
  assert.throws(
    () => ext.setup({ type: "b", summary: "b", run: () => ({}) }),
    /twice/,
  );
  const h = await testHost(ext);
  const { result, record } = await h.setup("acme", {
    answers: ["", "s3cret"],
    paths: { acme: "/usr/bin/acme" },
  });
  assert.deepEqual(record.printed, ["setting up in /sdktest/work"]);
  assert.deepEqual(record.prompts, [
    { question: "Scope ID?", default: "acme", secret: false },
    { question: "Acme token?", secret: true },
  ]);
  assert.deepEqual(record.secrets, { acme_token: "s3cret" });
  assert.deepEqual(record.commands, [
    { dir: "/sdktest/work", name: "/usr/bin/acme", args: ["login"] },
  ]);
  assert.deepEqual(result.connections, [
    { id: "acme", type: "acme", secret_refs: { token: "sdktest:acme_token" } },
  ]);
  assert.ok(!JSON.stringify(result).includes("s3cret"));
  assert.deepEqual(result.next, ["open-conduit config apply"]);
  h.close();
});

test("without interactive input a flow sees SetupNoInput and falls back", async () => {
  const h = await testHost(setupFlow());
  const { result, record } = await h.setup("acme", { noInput: true });
  assert.equal(record.prompts.length, 2);
  assert.deepEqual(result.connections, [{ id: "acme", type: "acme" }]);
  assert.deepEqual(result.summary, ["scope acme"]);
  h.close();
});

test("a setup's usage error crosses as invalid, no input as unsupported, anything else as internal", async () => {
  const h = await testHost(setupFlow());
  await assert.rejects(
    h.setup("acme", { args: ["--bad"] }),
    (err: unknown) =>
      err instanceof ProtocolError &&
      err.code === Code.Invalid &&
      err.detail === "unknown flag --bad",
  );
  await assert.rejects(
    h.setup("acme", { args: ["--crash"] }),
    (err: unknown) =>
      err instanceof ProtocolError &&
      err.code === Code.Internal &&
      !err.message.includes("secret detail") &&
      !err.detail.includes("secret detail"),
  );
  // A question it couldn't ask crosses as unsupported, with its text.
  await assert.rejects(
    h.setup("acme", { args: ["--region-prompt"], noInput: true }),
    (err: unknown) =>
      err instanceof ProtocolError &&
      err.code === Code.Unsupported &&
      err.detail === "acme needs --region",
  );
  await assert.rejects(h.setup("other"), /declares no setup other/);
  await assert.rejects(
    h.call("setup.run", { run: "r", type: "other", cwd: "/", state_dir: "/" }),
    refusedWith(Code.MethodNotFound),
  );
  h.close();
});

test("the leaky negative control's token is caught in its result", async () => {
  const h = await testHost(setupFlow({ leak: true }));
  const { result } = await h.setup("acme", { answers: ["", "s3cret"] });
  assert.ok(JSON.stringify(result).includes("s3cret"));
  h.close();
});

test("setup callbacks outside a run in progress are refused", async () => {
  const ext = extension("acme", { version: "0.1.0" }).operation("acme.print", {
    input: t.object({}),
    handler: async (_, { host }) => {
      await host.call("setup.print", { run: "stale", text: "x" }, t.any());
      return {};
    },
  });
  const h = await testHost(ext, { scopes: ["s1"] });
  await assert.rejects(h.operation("acme.print"), refusedWith(Code.Conflict));
  h.close();
});

test("a setup run gets the config file, state directory and dry run", async () => {
  let seen: unknown;
  const ext = extension("acme", { version: "0.1.0" }).setup({
    type: "acme",
    summary: "s",
    flags: [{ name: "region", value: "R", summary: "where it runs" }],
    firstRun: true,
    trial: true,
    run: (_, host) => {
      seen = {
        config: host.config && new TextDecoder().decode(host.config),
        stateDir: host.stateDir,
        dryRun: host.dryRun,
      };
      return {};
    },
  });
  assert.equal(ext.manifest.provides.setup?.first_run, true);
  assert.equal(ext.manifest.provides.setup?.trial, true);
  assert.deepEqual(ext.manifest.provides.setup?.flags, [
    { name: "region", value: "R", summary: "where it runs" },
  ]);
  const h = await testHost(ext);
  assert.deepEqual(
    (await h.setup("acme", { config: "{}", dryRun: true })).result,
    {},
  );
  assert.deepEqual(seen, {
    config: "{}",
    stateDir: "/sdktest/state",
    dryRun: true,
  });
  await h.setup("acme");
  assert.deepEqual(seen, {
    config: undefined,
    stateDir: "/sdktest/state",
    dryRun: false,
  });
  h.close();
});

test("a change of several edits crosses whole, and needs the edits option", async () => {
  const candidate: Candidate = {
    baseGeneration: "1",
    changes: [
      {
        id: "c1",
        state: ChangeState.Proposed,
        title: "Name both scopes",
        edits: [
          { op: "add", pointer: "/scopes/a/name", after: "A" },
          { op: "add", pointer: "/scopes/b/name", after: "B" },
        ],
      },
    ],
  };
  const build = (o?: { edits?: boolean }) =>
    extension("acme", { version: "0.1.0" }).configCandidate(() => candidate, o);
  assert.equal(build({ edits: true }).manifest.provides.candidate_edits, true);
  const h = await testHost(build({ edits: true }), { scopes: ["s1"] });
  assert.deepEqual(await h.configCandidate(testWork("w1")), candidate);
  h.close();
  const undeclared = await testHost(build(), { scopes: ["s1"] });
  await assert.rejects(
    undeclared.configCandidate(testWork("w1")),
    refusedWith(Code.Internal),
  );
  undeclared.close();
});
