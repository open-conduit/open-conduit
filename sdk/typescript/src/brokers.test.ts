// An executor's brokers and its remaining answers: the sandbox and
// container brokers a run reaches through the host, the validate kinds
// executor_mode, executor_playbook, executor_probe, executor_needs and
// executor_folder,
// and the container_attach and interactive_launch controls, each through
// the test host as the host reaches them, with a negative control for each.

import assert from "node:assert/strict";
import { after, describe, it } from "node:test";
import {
  Code,
  type ExecutorSpec,
  type LaunchPlan,
  ProtocolError,
  type RunHandle,
  extension,
  t,
} from "./index.ts";
import { testHost, testRunRequest } from "./testing.ts";
import type { Type } from "./schema.ts";

const finished: RunHandle = {
  wait: async () => ({ outcome: { kind: "completed" } }),
};

const notAdoptable = async (): Promise<RunHandle> => {
  throw new ProtocolError(Code.NotAdoptable);
};

/** An executor with only what a test adds. */
function only<S extends Type<unknown> = Type<Record<string, unknown>>>(
  more: Partial<ExecutorSpec<S>>,
) {
  return extension("hooks", { version: "0" }).executor<S>("hooks", {
    capabilities: { toolbelt: "none" },
    run: async () => finished,
    recover: notAdoptable,
    ...more,
  });
}

const Config = t.object({
  mode: t.optional(t.string()),
  playbook: t.optional(t.string()),
  program: t.optional(t.string()),
  dir: t.optional(t.string()),
});

describe("executor brokers", () => {
  it("plans a run's launch in its sandbox and adopts its wrapper on recovery", async () => {
    const planned: LaunchPlan[] = [];
    const ext = extension("boxed", { version: "0" }).executor("boxed", {
      capabilities: { toolbelt: "none", sandbox: true },
      run: async (r) => {
        await r.persistRecovery({ schema: "boxed.v1", data: { pid: 42 } });
        planned.push(
          await r.sandbox!.plan(
            { hosts: ["api.example.com"] },
            { argv: ["job", "--once"], dir: "/w" },
          ),
        );
        return finished;
      },
      recover: async (r, state) => {
        await r.sandbox!.adopt((state.data as { pid: number }).pid);
        await r.persistRecovery(state);
        return finished;
      },
    });
    assert.equal(
      ext.manifest.provides.executors?.[0]?.capabilities.sandbox,
      true,
    );
    const seen: unknown[] = [];
    const h = await testHost(ext, {
      sandbox: {
        plan: (needs, launch) => {
          seen.push(["plan", needs.hosts, launch.argv, launch.dir]);
          return {
            argv: ["wrap", "--", ...(launch.argv ?? [])],
            signals: "term",
            summary: "wrapped",
          };
        },
        adopt: (parent) => {
          if (parent !== 42) throw new ProtocolError(Code.NotAdoptable);
          seen.push(["adopt", parent]);
        },
      },
    });
    after(() => h.close());
    const x = h.executor("boxed");
    const request = testRunRequest({ context: { sandbox: true } });
    await (await x.run(request, () => {})).wait();
    assert.deepEqual(planned, [
      {
        argv: ["wrap", "--", "job", "--once"],
        env: [],
        signals: "term",
        summary: "wrapped",
        dir: "",
      },
    ]);
    await x.recover(
      request,
      { schema: "boxed.v1", data: { pid: 42 } },
      () => {},
    );
    assert.deepEqual(seen, [
      ["plan", ["api.example.com"], ["job", "--once"], "/w"],
      ["adopt", 42],
    ]);
    // Negative control: a wrapper that isn't the one launched isn't adopted.
    await assert.rejects(
      x.recover(request, { schema: "boxed.v1", data: { pid: 7 } }, () => {}),
      (err) => err instanceof ProtocolError && err.code === Code.NotAdoptable,
    );
  });

  it("gives no broker to a run whose binding names no sandbox, and passes the host's refusal on", async () => {
    let broker: unknown = "unset";
    const ext = extension("boxed", { version: "0" }).executor("boxed", {
      capabilities: { toolbelt: "none", sandbox: true },
      run: async (r) => {
        await r.persistRecovery({ schema: "boxed.v1", data: {} });
        broker = r.sandbox;
        if (r.sandbox)
          await r.sandbox.plan({ write: ["/etc"] }, { argv: ["x"] });
        return finished;
      },
      recover: notAdoptable,
    });
    const h = await testHost(ext, {
      sandbox: {
        plan: () => {
          throw new ProtocolError(
            Code.SandboxDenied,
            "write /etc is outside the policy",
          );
        },
        adopt: () => {},
      },
    });
    after(() => h.close());
    const x = h.executor("boxed");
    await x.run(testRunRequest(), () => {});
    assert.equal(broker, undefined);
    await assert.rejects(
      x.run(testRunRequest({ context: { sandbox: true } }), () => {}),
      (err) =>
        err instanceof ProtocolError &&
        err.code === Code.SandboxDenied &&
        /outside the policy/.test(err.message),
    );
  });

  it("gives the brokers only to an executor that declares them, and only where the host has one", async () => {
    const got: unknown[] = [];
    const spec = (capabilities: { container?: boolean }) => ({
      capabilities: { toolbelt: "none" as const, ...capabilities },
      run: async (r: Parameters<ExecutorSpec<Type<unknown>>["run"]>[0]) => {
        await r.persistRecovery({ schema: "c.v1", data: {} });
        got.push(r.container === undefined);
        if (r.container) await r.container.launch({}, { argv: ["x"] });
        return finished;
      },
      recover: notAdoptable,
    });
    // Negative control: an executor that doesn't declare container gets
    // no broker, whatever the request says.
    const ext = extension("c", { version: "0" })
      .executor("plain", spec({}))
      .executor("boxed", spec({ container: true }));
    const h = await testHost(ext);
    after(() => h.close());
    const request = testRunRequest({ context: { container: true } });
    await h.executor("plain").run(request, () => {});
    // A host with no container for the binding refuses the launch.
    await assert.rejects(
      h.executor("boxed").run(request, () => {}),
      (err) => err instanceof ProtocolError && err.code === Code.Unsupported,
    );
    assert.deepEqual(got, [true, false]);
  });

  it("launches in a container, adopts its exit and reattaches a wrapper", async () => {
    const got: unknown[] = [];
    const ext = extension("boxed", { version: "0" }).executor("boxed", {
      capabilities: { toolbelt: "none", container: true },
      run: async (r) => {
        await r.persistRecovery({ schema: "boxed.v1", data: {} });
        const plan = await r.container!.launch({}, { argv: ["job"] });
        got.push(plan.argv);
        return finished;
      },
      recover: async (r, state) => {
        const exit = await r.container!.adopt(false);
        got.push(exit);
        if (!exit.exited) {
          const plan = await r.container!.reattach("/run/1");
          got.push(plan.argv, plan.replays === true);
        }
        await r.persistRecovery(state);
        return finished;
      },
    });
    assert.equal(
      ext.manifest.provides.executors?.[0]?.capabilities.container,
      true,
    );
    let exited = true;
    let reattach = true;
    let refusal: string = Code.NotAdoptable;
    const h = await testHost(ext, {
      container: {
        launch: (_needs, launch) => ({
          argv: ["docker", "start", "-a", "c1"],
          summary: `container for ${launch.argv?.[0]}`,
        }),
        adopt: (alive) => (exited ? { exited: !alive, exitCode: 3 } : {}),
        reattach: (dir) => {
          if (!reattach) throw new ProtocolError(refusal);
          return { argv: ["docker", "attach", "c1", dir], replays: true };
        },
      },
    });
    after(() => h.close());
    const x = h.executor("boxed");
    const request = testRunRequest({ context: { container: true } });
    await x.run(request, () => {});
    const state = { schema: "boxed.v1", data: {} };
    await x.recover(request, state, () => {});
    exited = false;
    await x.recover(request, state, () => {});
    assert.deepEqual(got, [
      ["docker", "start", "-a", "c1"],
      { exited: true, exitCode: 3, interrupted: false },
      { exited: false, exitCode: 0, interrupted: false },
      ["docker", "attach", "c1", "/run/1"],
      true,
    ]);
    // Negative control: a container the provider can't reattach to isn't
    // adopted, and one it couldn't ask about is left to be asked about again.
    reattach = false;
    for (refusal of [Code.NotAdoptable, Code.AdoptionUnavailable]) {
      await assert.rejects(
        x.recover(request, state, () => {}),
        (err) => err instanceof ProtocolError && err.code === refusal,
      );
    }
  });
});

describe("executor answers", () => {
  it("names the resource mode a binding config requests", async () => {
    const ext = only({
      config: Config,
      resourceMode: (c) => c.mode ?? "",
    });
    assert.equal(ext.manifest.provides.executors?.[0]?.resource_mode, true);
    const h = await testHost(ext);
    after(() => h.close());
    const x = h.executor("hooks");
    assert.equal(await x.resourceMode({ mode: "fresh" }), "fresh");
    assert.equal(await x.resourceMode({}), "");
    // A config the schema refuses names no mode.
    assert.equal(await x.resourceMode({ mode: 3 }), "");
    // Negative control: without the hook nothing is declared or asked.
    const bare = only({ config: Config });
    assert.equal(
      bare.manifest.provides.executors?.[0]?.resource_mode,
      undefined,
    );
    const plain = await testHost(bare);
    after(() => plain.close());
    assert.equal(
      await plain.executor("hooks").resourceMode({ mode: "fresh" }),
      "",
    );
  });

  it("names the playbook a binding config starts its turns on", async () => {
    const h = await testHost(
      only({ config: Config, playbook: (c) => c.playbook ?? "" }),
    );
    after(() => h.close());
    const x = h.executor("hooks");
    assert.equal(await x.playbook({ playbook: "work-issue" }), "work-issue");
    assert.equal(await x.playbook({}), "");
    // Negative control: a playbook hook that throws answers none, as the
    // host reads a failed call, rather than a stale or partial name.
    const broken = await testHost(
      only({
        config: Config,
        playbook: () => {
          throw new Error("no playbook");
        },
      }),
    );
    after(() => broken.close());
    assert.equal(await broken.executor("hooks").playbook({}), "");
  });

  it("names the version probe for a binding config", async () => {
    const h = await testHost(
      only({
        config: Config,
        versionProbe: (c) =>
          c.program
            ? { argv: [c.program, "--version"], env: ["HOME=/tmp"] }
            : undefined,
      }),
    );
    after(() => h.close());
    const x = h.executor("hooks");
    assert.deepEqual(await x.versionProbe({ program: "steps" }), {
      argv: ["steps", "--version"],
      env: ["HOME=/tmp"],
    });
    // Negative control: no program, no probe, rather than an empty argv.
    assert.equal(await x.versionProbe({}), undefined);
    const empty = await testHost(
      only({ config: Config, versionProbe: () => ({ argv: [] }) }),
    );
    after(() => empty.close());
    assert.equal(await empty.executor("hooks").versionProbe({}), undefined);
  });

  it("declares where its session is in a Work's home", () => {
    const decl = (paths?: string[]) =>
      only(paths ? { sessionPaths: paths } : {}).manifest.provides
        .executors?.[0];
    assert.deepEqual(decl(["sessions"])?.session_paths, ["sessions"]);
    assert.equal(decl()?.session_paths, undefined);
  });

  it("names what every launch of a binding config needs", async () => {
    const h = await testHost(
      only({
        config: Config,
        launchNeeds: (c, passEnv) =>
          c.program
            ? {
                write: ["{workspace}"],
                hosts: passEnv.includes("API_HOST")
                  ? []
                  : [`${c.program}.example.com`],
              }
            : undefined,
      }),
    );
    after(() => h.close());
    const x = h.executor("hooks");
    assert.deepEqual(await x.launchNeeds({ program: "steps" }), {
      write: ["{workspace}"],
      hosts: ["steps.example.com"],
    });
    assert.deepEqual(await x.launchNeeds({ program: "steps" }, ["API_HOST"]), {
      write: ["{workspace}"],
    });
    // Negative control: no program, no needs, rather than an empty set.
    assert.equal(await x.launchNeeds({}), undefined);
    const empty = await testHost(
      only({ config: Config, launchNeeds: () => ({ hosts: [] }) }),
    );
    after(() => empty.close());
    assert.equal(await empty.executor("hooks").launchNeeds({}), undefined);
  });

  it("adapts a binding config to its included folder, refusing what it can't", async () => {
    const seen: unknown[] = [];
    const h = await testHost(
      only({
        config: Config,
        folderConfig: (c, folder, resource) => {
          seen.push([folder, resource]);
          if (c.dir === "..") throw new Error("leaves the folder at ../secret");
          const dir = typeof c.dir === "string" ? c.dir : "";
          if (dir && !dir.startsWith("/"))
            return { ...c, dir: `${folder}/${dir}` };
          return resource || dir ? c : { ...c, dir: folder };
        },
      }),
    );
    after(() => h.close());
    const x = h.executor("hooks");
    assert.deepEqual(await x.folderConfig({ dir: "src" }, "/work/web", true), {
      dir: "/work/web/src",
    });
    assert.deepEqual(await x.folderConfig({}, "/work/web", false), {
      dir: "/work/web",
    });
    assert.deepEqual(await x.folderConfig({}, "/work/web", true), {});
    assert.deepEqual(seen, [
      ["/work/web", true],
      ["/work/web", false],
      ["/work/web", true],
    ]);
    // Negative control: a refusal rejects the binding, without its text.
    await assert.rejects(
      x.folderConfig({ dir: ".." }, "/work/web", true),
      (err) =>
        err instanceof ProtocolError &&
        err.code === Code.Invalid &&
        !/secret/.test(err.message),
    );
    // And an answer that isn't a config object is refused too.
    const bad = await testHost(
      only({ folderConfig: () => [] as unknown as Record<string, unknown> }),
    );
    after(() => bad.close());
    await assert.rejects(
      bad.executor("hooks").folderConfig({}, "/f", false),
      (err) => err instanceof ProtocolError && err.code === Code.Invalid,
    );
    // Without the hook the config stands as written.
    const plain = await testHost(only({}));
    after(() => plain.close());
    assert.deepEqual(
      await plain.executor("hooks").folderConfig({ dir: "src" }, "/f", false),
      { dir: "src" },
    );
  });
});

describe("executor controls", () => {
  it("answers the launch an operator's takeover runs in the binding's container", async () => {
    const ext = only({
      config: Config,
      containerAttach: async (r) => ({
        needs: { hosts: ["api.example.com"] },
        launch: {
          argv: ["sh", "-l"],
          dir: "/workspace",
          env: [
            `HOME=${r.home}`,
            `WORK=${r.work.id}`,
            `TOKEN=${r.secrets.token}`,
          ],
        },
      }),
    });
    assert.equal(
      ext.manifest.provides.executors?.[0]?.controls?.container_attach,
      true,
    );
    const h = await testHost(ext);
    after(() => h.close());
    const x = h.executor("hooks");
    const work = testRunRequest({ workId: "w1" }).work;
    assert.deepEqual(
      await x.containerAttach(
        work,
        { dir: "src" },
        {
          secrets: { token: "t" },
          home: "/home/w1",
        },
      ),
      {
        needs: { hosts: ["api.example.com"] },
        launch: {
          argv: ["sh", "-l"],
          dir: "/workspace",
          env: ["HOME=/home/w1", "WORK=w1", "TOKEN=t"],
        },
      },
    );
    // Negative control: a stored config that no longer matches runs nothing.
    await assert.rejects(
      x.containerAttach(work, { dir: 3 }),
      (err) => err instanceof ProtocolError && err.code === Code.Invalid,
    );
    // And an executor without the control is refused without a call.
    const plain = await testHost(only({}));
    after(() => plain.close());
    await assert.rejects(
      plain.executor("hooks").containerAttach(work, {}),
      (err) => err instanceof ProtocolError && err.code === Code.Unsupported,
    );
  });

  it("answers the command that starts an interactive session on a playbook", async () => {
    let asked: unknown;
    const ext = only({
      interactiveLaunch: async (r) => {
        asked = r;
        return {
          argv: [
            r.program || "hooks-cli",
            "--playbook",
            `${r.filesDir}/${r.name}.md`,
          ],
          dir: r.dir,
          setEnv: { HOOKS_ALLOW: r.allow.join(",") },
        };
      },
      launchNames: ["hk"],
    });
    const decl = ext.manifest.provides.executors?.[0];
    assert.equal(decl?.controls?.interactive_launch, true);
    assert.deepEqual(decl?.launch_names, ["hk"]);
    const h = await testHost(ext);
    after(() => h.close());
    assert.deepEqual(
      await h.executor("hooks").interactiveLaunch({
        playbook: "---\nname: setup\n---\nSet up.",
        name: "setup",
        allow: ["open-conduit config"],
        dir: "/repo",
        filesDir: "/files",
      }),
      {
        argv: ["hooks-cli", "--playbook", "/files/setup.md"],
        dir: "/repo",
        set_env: { HOOKS_ALLOW: "open-conduit config" },
      },
    );
    assert.deepEqual(asked, {
      playbook: "---\nname: setup\n---\nSet up.",
      name: "setup",
      summary: "",
      allow: ["open-conduit config"],
      dir: "/repo",
      filesDir: "/files",
      program: "",
    });
    // Negative control: an executor without the control is refused without a call.
    const plain = await testHost(only({}));
    after(() => plain.close());
    await assert.rejects(
      plain
        .executor("hooks")
        .interactiveLaunch({ playbook: "", name: "setup" }),
      (err) => err instanceof ProtocolError && err.code === Code.Unsupported,
    );
  });

  it("refuses launch names the manifest rules refuse", () => {
    const launch = async () => ({ argv: ["x"] });
    assert.throws(
      () => only({ launchNames: ["hk"] }),
      /need an interactiveLaunch/,
    );
    assert.throws(
      () => only({ interactiveLaunch: launch, launchNames: ["Not A Name"] }),
      /is not a name/,
    );
    assert.throws(
      () => only({ interactiveLaunch: launch, launchNames: ["hooks"] }),
      /repeats a name/,
    );
    assert.throws(
      () =>
        only({ interactiveLaunch: launch, launchNames: ["other"] }).executor(
          "other",
          {
            capabilities: { toolbelt: "none" },
            run: async () => finished,
            recover: notAdoptable,
          },
        ),
      /repeats an executor name or launch name/,
    );
  });
});
