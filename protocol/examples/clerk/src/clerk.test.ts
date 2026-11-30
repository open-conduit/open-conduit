// clerk over the SDK's test host: proposals made through the host's config
// service, the candidate built from the approved ones on a handle the host
// holds, and the init flow. The sloppy mode, the negative control, is
// refused where the host refuses it. `make certify` and
// `make ts-config-check` cover the packaged binary against a real host.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Code, ProtocolError } from "@open-conduit/sdk";
import {
  Redacted,
  configHash,
  testHost,
  testScope,
  testWork,
} from "@open-conduit/sdk/testing";
import { build, kind } from "./clerk.ts";

const configText = JSON.stringify(
  {
    scopes: { s1: { name: "Team", enabled: true } },
    connections: [
      { id: "prod", type: "acme", secret_refs: { token: "keyring:acme" } },
    ],
  },
  null,
  2,
);

async function serve(o: { sloppy?: boolean; validate?: boolean } = {}) {
  const host = await testHost(build(o), {
    config: {
      text: configText,
      generation: "3",
      ...(o.validate === false
        ? {
            validate: (text: string) =>
              text.includes('"name": ""')
                ? [
                    {
                      path: "/scopes/s1/name",
                      code: "empty",
                      message: "a name is required",
                    },
                  ]
                : [],
          }
        : {}),
    },
  });
  await host.configure([
    {
      scope_id: "s1",
      type: "clerk",
      name: "clerk",
      config: { approve: ["/scopes/s1/name"] },
    },
  ]);
  return host;
}

const work = testWork("sdktest-work", { kind, scope_id: "s1" });

test("the manifest declares the candidate, its permission and the setup flow", () => {
  const m = build().manifest;
  assert.equal(m.provides.config_candidate, true);
  assert.deepEqual(m.permissions, ["config.read"]);
  assert.deepEqual(m.provides.work_kinds, [{ kind }]);
  assert.deepEqual(m.provides.routes, [{ handler: "clerk" }]);
  assert.equal(m.provides.setup?.type, "clerk");
});

test("approved changes make the candidate's handle; the rest wait for the operator", async (t) => {
  const host = await serve();
  t.after(() => host.close());
  assert.equal(await host.configCandidate(work), undefined);

  let out = await host.operation("clerk.propose", {
    op: "replace",
    pointer: "/scopes/s1/name",
    value: "Platform",
    why: "the team was renamed",
  });
  assert.deepEqual(out.output, { id: "c1", state: "approved", before: "Team" });
  out = await host.operation("clerk.propose", {
    op: "replace",
    pointer: "/connections/0/secret_refs/token",
    value: "keyring:other",
    why: "rotate",
  });
  // The reference it replaces reaches clerk redacted.
  assert.deepEqual(out.output, {
    id: "c2",
    state: "proposed",
    before: Redacted,
  });

  const c = await host.configCandidate(work);
  assert.ok(c?.handle);
  assert.equal(c.baseGeneration, "3");
  assert.deepEqual(
    c.changes?.map((x) => [x.id, x.state, x.before, x.after]),
    [
      ["c1", "approved", "Team", "Platform"],
      ["c2", "proposed", Redacted, "keyring:other"],
    ],
  );
  // The operator is served the text with the approved change alone, its
  // reference intact.
  const text = host.configText(c.handle)!;
  assert.ok(text.includes('"Platform"') && text.includes('"keyring:acme"'));
  assert.ok(!text.includes("keyring:other"));
  assert.equal(c.hash, configHash(text));
});

test("a candidate the host finds invalid offers nothing to apply", async (t) => {
  const host = await serve({ validate: false });
  t.after(() => host.close());
  await host.operation("clerk.propose", {
    op: "replace",
    pointer: "/scopes/s1/name",
    value: "",
    why: "clear it",
  });
  const c = await host.configCandidate(work);
  assert.equal(c?.handle, undefined);
  assert.deepEqual(c?.changes?.[0]?.problems, ["a name is required"]);
});

test("a change the configuration doesn't take is refused when proposed", async (t) => {
  const host = await serve();
  t.after(() => host.close());
  await host.operation("clerk.propose", {
    op: "add",
    pointer: "/scopes/s1/labels",
    value: ["a"],
    why: "label it",
  });
  await assert.rejects(
    host.operation("clerk.propose", {
      op: "remove",
      pointer: "/scopes/s9",
      why: "gone",
    }),
    (err: unknown) => err instanceof ProtocolError && err.code === Code.Invalid,
  );
  const c = await host.configCandidate(work);
  assert.deepEqual(
    c?.changes?.map((x) => x.state),
    ["proposed"],
  );
});

test("the sloppy mode's pointer is refused by the config service", async (t) => {
  const host = await serve({ sloppy: true });
  t.after(() => host.close());
  await assert.rejects(
    host.operation("clerk.propose", {
      op: "replace",
      pointer: "/scopes/s1/name",
      value: "Platform",
      why: "renamed",
    }),
    (err: unknown) => err instanceof ProtocolError && err.code === Code.Invalid,
  );
  assert.equal(await host.configCandidate(work), undefined);
});

test("init clerk asks for the scope and what to approve", async (t) => {
  const host = await testHost(build());
  t.after(() => host.close());
  const { result, record } = await host.setup("clerk", {
    answers: ["team"],
    choices: [1],
  });
  assert.deepEqual(record.prompts, [
    { question: "Scope ID", default: "clerk", secret: false },
  ]);
  assert.deepEqual(record.printed, ["Approved in advance: /scopes/team/name."]);
  assert.deepEqual(result.scope, {
    id: "team",
    name: "team",
    enabled: true,
    extensions: [
      {
        type: "clerk",
        name: "clerk",
        config: { approve: ["/scopes/team/name"] },
      },
    ],
  });

  // With flags and no interactive input, it asks nothing.
  const flags = await host.setup("clerk", {
    args: ["--scope", "ops", "--approve", "/scopes/ops"],
    noInput: true,
  });
  assert.equal(flags.record.prompts.length, 0);
  assert.deepEqual(
    (flags.result.scope as { extensions: { config: unknown }[] }).extensions[0]
      ?.config,
    { approve: ["/scopes/ops"] },
  );
  // Without input or flags it falls back to approving nothing.
  const bare = await host.setup("clerk", { noInput: true });
  assert.deepEqual(bare.record.printed, [
    "Every change clerk's Work proposes waits for you.",
  ]);

  for (const args of [["--approve", "scopes"], ["--force"], ["--scope", "Bad"]])
    await assert.rejects(
      host.setup("clerk", { args }),
      (err: unknown) =>
        err instanceof ProtocolError && err.code === Code.Invalid,
    );
});

test("the clerk route opens one clerk.change Work per request", async (t) => {
  const host = await testHost(build());
  t.after(() => host.close());
  const key = { source: "github", external_id: "issue-12" };
  const route = {
    name: "config",
    handler: "clerk",
    binding: "agent",
    config: {},
  };
  const scope = testScope("s1");
  const opened = await host.route("clerk", {
    event: { type: "github.issue.opened", correlation_key: key },
    scope,
    route,
  });
  assert.equal(opened.match, true);
  assert.equal(opened.kind, kind);
  assert.equal(opened.create_id, "github/issue-12");
  assert.deepEqual(opened.attach_keys, [key]);
  const keyless = await host.route("clerk", {
    event: { type: "github.push" },
    scope,
    route,
  });
  assert.equal(keyless.match, false);
});
