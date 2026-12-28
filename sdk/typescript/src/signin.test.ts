import assert from "node:assert/strict";
import { test } from "node:test";
import { OperationError, ProtocolError } from "./errors.ts";
import { extension } from "./extension.ts";
import { testHost } from "./testing.ts";

const signedInAt = "2026-12-28T10:00:00.000Z";

function desk() {
  return extension("desk", { version: "1.0.0" }).signIns({
    kinds: {
      account: {
        summary: "a person's account at the desk",
        args: [{ name: "region", summary: "where it is", required: true }],
      },
    },
    start: async (r, ctx) => {
      if (r.args["region"] === "moon")
        throw new OperationError("no_such_region", "there is no desk there");
      await ctx.host.keepSecret(
        r.name,
        JSON.stringify({ by: r.caller.id, token: "" }),
      );
      return {
        url: `https://desk.example/in?back=${encodeURIComponent(r.redirect)}`,
        state: "s1",
        expiresAt: new Date(signedInAt),
      };
    },
    complete: async (name, query, ctx) => {
      const kept = await ctx.host.keptSecret(name);
      if (
        kept === undefined ||
        new URLSearchParams(query).get("state") !== "s1"
      )
        throw new OperationError("sign_in_expired", "start it again");
      await ctx.host.keepSecret(name, "t0k");
      return { name, kind: "account", state: "signed_in", at: signedInAt };
    },
    list: async (ctx) =>
      (await ctx.host.keptSecret("mine")) === undefined
        ? []
        : [{ name: "mine", kind: "account", state: "signed_in" }],
    forget: async (name, ctx) => ctx.host.dropSecret(name),
  });
}

test("a sign-in is started, completed, listed and forgotten", async () => {
  const ext = desk();
  const h = await testHost(ext, { takenSecrets: ["theirs"] });
  assert.deepEqual(ext.manifest.provides.sign_ins, [
    {
      name: "account",
      summary: "a person's account at the desk",
      args: [{ name: "region", summary: "where it is", required: true }],
    },
  ]);
  const args = { region: "north" };
  assert.deepEqual(await h.startSignIn("account", "mine", { args }), {
    url: "https://desk.example/in?back=https%3A%2F%2Fapp.example%2Fback",
    state: "s1",
    expires_at: signedInAt,
  });
  await assert.rejects(
    h.completeSignIn("mine", "code=c&state=other"),
    (err) => err instanceof OperationError && err.code === "sign_in_expired",
  );
  const done = await h.completeSignIn("mine", "code=c&state=s1");
  assert.equal(done.state, "signed_in");
  assert.equal(h.keptSecrets.get("mine"), "t0k");
  assert.equal((await h.signIns()).length, 1);
  await h.forgetSignIn("mine");
  assert.deepEqual(await h.signIns(), []);
  await assert.rejects(
    h.startSignIn("account", "theirs", { args }),
    (err) => err instanceof ProtocolError && err.code === "conflict",
  );
  await assert.rejects(
    h.startSignIn("account", "mine", { args: { region: "moon" } }),
    (err) => err instanceof OperationError && err.code === "no_such_region",
  );
});
