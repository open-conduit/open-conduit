// Resource, sandbox and tunnel providers: provider.*, sandbox_provider.*,
// tunnel.run and their validate kinds, as protocol/sdk serves
// sdk.Extension.Providers, Sandboxes and Tunnels, over the test host.
// Reference providers held in memory (a relay on loopback for the tunnel)
// pass checkResourceProvider, checkSandboxProvider and checkTunnelProvider
// (the example package, yard, is run under a real host: integration
// TestTSYard). The negative controls are providers that break one part
// each: a lease made anew on every acquire, a lookup that ignores the
// owner or creates, a reconcile that releases a running owner's lease, a
// sandbox that widens its policy or adopts a plan it never made, and a
// tunnel that publishes a URL with credentials, relays somewhere else or
// accepts any config. Those of checkResourceInstances are beside it below.

import assert from "node:assert/strict";
import { createServer as createHTTPServer } from "node:http";
import { type AddressInfo, type Server, createServer, connect } from "node:net";
import { test } from "node:test";
import {
  Code,
  ConfigError,
  OperationError,
  OutageError,
  ProtocolError,
} from "./errors.ts";
import { extension } from "./extension.ts";
import {
  type InstanceRequest,
  type ResourceAcquisition,
  type ResourceInstances,
  type ResourceOut,
  type ResourceProviderSpec,
  ResourceSetupError,
  type ResourceStatusFn,
} from "./resources.ts";
import type { SandboxProviderSpec } from "./sandbox.ts";
import { t } from "./schema.ts";
import {
  type TestSite,
  checkResourceInstances,
  checkResourceProvider,
  checkSandboxProvider,
  checkTunnelProvider,
  sandboxDigest,
  testHost,
} from "./testing.ts";
import { TunnelConfigError, type TunnelProviderSpec } from "./tunnel.ts";
import type { ResourceOwner, SandboxNeeds } from "./wire.ts";

const owner: ResourceOwner = {
  scope_id: "s1",
  work_id: "w1",
  execution_id: "e1",
};

// Resource providers.

const resourceConfig = t.object({
  mode: t.optional(t.enum(["fresh", "work", "shared"])),
  setup: t.optional(t.array(t.string())),
  remote: t.optional(t.boolean()),
});

type ResourceBreaks = {
  /** Makes a new lease on every acquire. */
  freshEveryTime?: boolean;
  /** Says every acquire made the resource. */
  alwaysCreated?: boolean;
  /** Answers a lookup whoever asks. */
  anyOwner?: boolean;
  /** Makes a lease for a reference it doesn't know. */
  lookupCreates?: boolean;
  /** Answers a fresh lease to any execution of its Work. */
  workWideFresh?: boolean;
  /** Releases every lease on reconcile, running owners' too. */
  releasesRunning?: boolean;
  /** Names another version each time a resource is handed out. */
  driftingSnapshot?: boolean;
  /** Brings the newest version into the resource when it is asked for it. */
  refreshBringsIn?: boolean;
  /** Refreshes a lease whoever asks. */
  refreshesAnyones?: boolean;
  /** Says there is a newer version, and nothing of how to get it. */
  silentRefresh?: boolean;
  /** Says the version it holds is the newest when the host only looks. */
  blindLook?: boolean;
  /** Refuses the host a look. */
  refusesLook?: boolean;
  /** Makes the newest version, whatever version is asked for. */
  ignoresVersion?: boolean;
  /** Refuses a version that is gone, but keeps what it had begun. */
  leavesRefused?: boolean;
  /** Reads the newest version, whatever version is asked for. */
  readsNewest?: boolean;
  /** Refuses a read that names a file that isn't there. */
  readsAllOrNone?: boolean;
  /** Reads nothing of a directory. */
  readsNoDirectory?: boolean;
  /** Reads another version for one that is gone. */
  readsGone?: boolean;
  /** Makes the resource as it reads it. */
  readMakes?: boolean;
};

/** The files the reference provider's resource holds at a version. */
const resourceFiles = (version: string): Record<string, string> => ({
  "RULES.md": `the rules at ${version}`,
  "rules/a.md": `a at ${version}`,
  "rules/b/c.md": `c at ${version}`,
});

interface Lease {
  ref: string;
  owner: ResourceOwner;
  mode: string;
  site?: string;
  /** The version it holds. */
  at: string;
}

/** The reference provider: leases in memory, a directory name for each. */
function referenceResources(breaks: ResourceBreaks = {}): ResourceProviderSpec<
  typeof resourceConfig
> & {
  leases: Map<string, Lease>;
} {
  const leases = new Map<string, Lease>();
  let n = 0;
  const key = (o: ResourceOwner, mode: string) =>
    mode === "shared"
      ? `${o.scope_id}/shared`
      : mode === "work"
        ? `${o.scope_id}/${o.work_id}/work`
        : `${o.scope_id}/${o.work_id}/${o.execution_id}/fresh`;
  const out = (l: Lease): ResourceOut => ({
    kind: "dir",
    ref: l.ref,
    dir: `/ws/${l.ref}`,
    data: { schema: "mem.lease.v1", data: { mode: l.mode } },
    remadeNote: "Unsaved files are gone.",
    snapshot: breaks.driftingSnapshot ? `v${++n}` : l.at,
    ...(l.site ? { site: l.site } : {}),
  });
  return {
    leases,
    modes: ["fresh", "work", "shared"],
    config: resourceConfig,
    validate: (c) => {
      if (c.mode === "shared" && c.setup?.length)
        throw new ConfigError(
          "/setup",
          "shared_setup",
          "a shared resource runs no setup",
        );
    },
    modeDefault: (c) => c.mode ?? "",
    sandboxWorkspace: (c, mode) => {
      if ((mode || c.mode) === "shared")
        throw new Error(
          "a shared directory is outside the sandbox; use mode work",
        );
      if (c.setup?.length) throw new Error("setup runs outside the sandbox");
    },
    needsSite: (c) => c.remote === true,
    acquire: async (a) => {
      const mode = a.mode || a.config.mode || "fresh";
      const k = breaks.freshEveryTime ? `${++n}` : key(a.owner, mode);
      let l = leases.get(k);
      const created = l === undefined || breaks.alwaysCreated === true;
      if (l === undefined) {
        const gone = a.version !== "" && !/^v[12]/.test(a.version);
        const refuse = gone && !breaks.ignoresVersion;
        const at = breaks.ignoresVersion ? "v1" : a.version || "v1";
        l = { ref: `lease-${++n}`, owner: a.owner, mode, at };
        if (refuse && breaks.leavesRefused) leases.set(k, l);
        if (refuse) throw new ProtocolError(Code.ResourceVersion);
        if (a.site) l.site = a.site.id;
        leases.set(k, l);
      }
      if (a.site) {
        const r = await a.site.run({ argv: ["mkdir", "-p", `/ws/${l.ref}`] });
        a.log(`made at ${a.site.id}: exit ${r.exitCode}\n`);
      }
      if (a.config.setup?.length) {
        a.log(`ran ${a.config.setup.join(" ")}\n`);
        if (a.config.setup[0] === "false")
          throw new ResourceSetupError(out(l), "setup exited 1");
      }
      return { ...out(l), created };
    },
    lookup: (o, ref) => {
      for (const l of leases.values())
        if (
          l.ref === ref &&
          (breaks.anyOwner ||
            (l.owner.scope_id === o.scope_id &&
              l.owner.work_id === o.work_id &&
              (l.mode !== "fresh" ||
                breaks.workWideFresh ||
                l.owner.execution_id === o.execution_id)))
        )
          return out(l);
      const held = [...leases.values()].some((l) => l.ref === ref);
      if (breaks.lookupCreates && !held) {
        const l = { ref, owner: o, mode: "fresh", at: "v1" };
        leases.set(`made/${ref}`, l);
        return out(l);
      }
      throw new ProtocolError(Code.ResourceNotFound, "no such lease");
    },
    refresh: async (r) => {
      const latest = `v2${r.hostEnv.CHANNEL ?? ""}`;
      if (r.look) {
        if (breaks.refusesLook) throw new Error("ask me properly");
        if (r.site) await r.site.run({ argv: ["newest"] });
        return { latest: breaks.blindLook ? "v1" : latest };
      }
      if (r.config.remote)
        throw new OperationError("offline", "the archive is closed");
      if (r.ref === "") return { snapshot: latest, latest };
      const l = [...leases.values()].find(
        (l) =>
          l.ref === r.ref &&
          (breaks.refreshesAnyones || l.owner.work_id === r.owner.work_id),
      );
      if (l === undefined)
        throw new ProtocolError(Code.ResourceNotFound, "no such lease");
      const snapshot = l.at;
      if (breaks.refreshBringsIn) l.at = latest;
      return {
        snapshot,
        latest,
        next: breaks.silentRefresh ? "" : "Copy it in.",
      };
    },
    read: async (r) => {
      if (r.site) await r.site.run({ argv: ["cat", ...r.files] });
      if (!/^v[12]/.test(r.version) && !breaks.readsGone)
        throw new ProtocolError(Code.ResourceVersion);
      if (breaks.readMakes) {
        const l = { ref: `lease-${++n}`, owner: r.owner, mode: "work" };
        for (const mode of ["work", "fresh"])
          leases.set(key(r.owner, mode), { ...l, at: r.version });
      }
      const all = resourceFiles(breaks.readsNewest ? "v2" : r.version);
      const out: Record<string, string> = {};
      for (const f of r.files) {
        const found = Object.entries(all).filter(([name]) =>
          f.endsWith("/")
            ? name.startsWith(f) && !breaks.readsNoDirectory
            : name === f,
        );
        if (found.length === 0 && breaks.readsAllOrNone)
          throw new Error(`no ${f}`);
        for (const [name, text] of found) out[name] = text;
      }
      return out;
    },
    reconcile: async (status) => {
      const report = { active: 0, released: 0, removed: 0, retained: 0 };
      for (const [k, l] of leases) {
        const st = await status(l.owner);
        const done =
          l.mode === "fresh"
            ? st.executionDone
            : l.mode === "work"
              ? st.workDone
              : false;
        if (breaks.releasesRunning || (st.known && done)) {
          leases.delete(k);
          report.released++;
        } else report.active++;
      }
      return report;
    },
    sweep: async (status) => {
      const removed = [];
      for (const [k, l] of leases)
        if (!(await status(l.owner)).known) {
          leases.delete(k);
          removed.push({ ref: l.ref, mode: l.mode, spare: "owner_unknown" });
        }
      return { removed };
    },
    unsaved: () =>
      [...leases.values()]
        .filter((l) => l.mode === "work")
        .map((l) => ({
          ref: l.ref,
          mode: l.mode,
          path: `/ws/${l.ref}`,
          kept: "uncommitted",
        })),
  };
}

function resourceExtension(spec: ResourceProviderSpec<typeof resourceConfig>) {
  return extension("mem", { version: "0.1.0" }).resourceProvider("mem", spec);
}

test("the manifest declares each provider type with what its spec gives", () => {
  const spec = referenceResources();
  const ext = resourceExtension(spec)
    .resourceProvider("plain", {
      modes: ["fresh"],
      acquire: () => ({ kind: "dir", ref: "r", data: {} }),
      lookup: () => ({ kind: "dir", ref: "r", data: {} }),
      reconcile: () => ({ active: 0, released: 0, removed: 0, retained: 0 }),
      fields: [{ name: "path", help: "where" }],
      settings: [{ field: "path", type: "string" }],
    })
    .sandboxProvider("fence", referenceSandbox())
    .tunnelProvider("relay", {
      ...referenceTunnel(),
      fields: [{ name: "bind", help: "the address to listen on" }],
    });
  assert.deepEqual(ext.manifest.provides.resources, [
    {
      type: "mem",
      modes: ["fresh", "work", "shared"],
      mode_default: true,
      sandbox: true,
      sweep: true,
      unsaved: true,
      refresh: true,
      read: true,
      sites: true,
    },
    {
      type: "plain",
      modes: ["fresh"],
      settings: [{ field: "path", type: "string" }],
      fields: [{ name: "path", help: "where" }],
    },
  ]);
  assert.deepEqual(ext.manifest.provides.sandboxes, [{ type: "fence" }]);
  assert.deepEqual(ext.manifest.provides.tunnels, [
    {
      type: "relay",
      fields: [{ name: "bind", help: "the address to listen on" }],
    },
  ]);
  assert.throws(() => ext.resourceProvider("mem", spec), /registered twice/);
  assert.throws(
    () =>
      extension("x", { version: "0" }).resourceProvider("odd", {
        ...spec,
        modes: ["fresh", "fresh"],
      }),
    /distinct shared, work or fresh/,
  );
  assert.throws(
    () =>
      extension("x", { version: "0" }).resourceProvider("none", {
        ...spec,
        modes: [],
      }),
    /must list its modes/,
  );
  const { acquire, ...rest } = spec;
  assert.ok(acquire);
  assert.throws(
    () => extension("x", { version: "0" }).resourceProvider("half", rest),
    /needs acquire, lookup and reconcile/,
  );
});

// Providers of what a run has made while it keeps going.

type InstanceBreaks = {
  /** Makes another each time it is asked, looking for none. */
  neverLooks?: boolean;
  /** Says that nothing was made when it can't tell. */
  guesses?: boolean;
  /** Refuses with an error that says nothing of whether one was made. */
  vagueRefusal?: boolean;
  /** Removes only what the host has heard the name of. */
  removesByRef?: boolean;
  /** Says that it is removed when the service can't be reached. */
  forgetsRemoval?: boolean;
  /** Has nothing to say of one that is gone. */
  reachesGone?: boolean;
};

const branchConfig = t.object({ project: t.string() });

/** The reference provider: tickets in a service that makes another each time it is asked to, and can be searched by tag. */
function referenceTickets(breaks: InstanceBreaks = {}) {
  const service = {
    held: new Map<string, string>(),
    down: false,
    full: false,
    loses: false,
  };
  let n = 0;
  const reachable = () => {
    if (service.down) throw new Error("connection refused");
  };
  const tagged = (id: string) => {
    reachable();
    return [...service.held].filter(([, tag]) => tag === id).map(([r]) => r);
  };
  const make = (r: InstanceRequest<{ project: string }>) => {
    const [found] = breaks.neverLooks ? [] : tagged(r.id);
    if (found !== undefined) return { ref: found };
    reachable();
    if (service.full) {
      if (breaks.vagueRefusal) throw new Error("no more tickets");
      throw new OperationError("ticket_limit", "no more tickets");
    }
    const ref = `${r.config.project}-${++n}`;
    service.held.set(ref, r.id);
    if (service.loses) {
      service.loses = false;
      throw new Error("connection reset");
    }
    return { ref };
  };
  const instances: ResourceInstances<{ project: string }> = {
    accesses: [
      { name: "write", kind: "ticket", summary: "Read and change it." },
      { name: "read", kind: "ticket" },
      { name: "audit", kind: "log" },
    ],
    make: (r) => {
      try {
        return make(r);
      } catch (err) {
        if (breaks.guesses && !(err instanceof OperationError))
          throw new OperationError("not_made", "it wasn't made");
        throw err;
      }
    },
    reach: (r, access) => {
      const [ref] = tagged(r.id);
      if (ref === undefined && !breaks.reachesGone)
        throw new ProtocolError(Code.ResourceNotFound);
      return {
        handle: { ticket: ref ?? "" },
        secrets: { key: `${access}-key` },
        note: "Send `key` with each request.",
      };
    },
    remove: (r) => {
      if (service.down && breaks.forgetsRemoval) return;
      for (const ref of tagged(r.id))
        if (!breaks.removesByRef || ref === r.ref) service.held.delete(ref);
    },
  };
  return { service, instances };
}

async function checkTickets(breaks: InstanceBreaks = {}): Promise<void> {
  const { service, instances } = referenceTickets(breaks);
  const h = await testHost(
    extension("tickets", { version: "0.1.0" }).resourceProvider("tickets", {
      config: branchConfig,
      instances,
    }),
  );
  await checkResourceInstances({
    provider: h.resourceProvider("tickets"),
    accesses: instances.accesses,
    config: { project: "ops" },
    made: () => service.held.size,
    loseAnswer: () => {
      service.loses = true;
    },
    reachable: (yes) => {
      service.down = !yes;
    },
    refusing: (yes) => {
      service.full = yes;
    },
  });
}

test("the reference provider of instances keeps their contract", () =>
  checkTickets());

for (const [breaks, message] of [
  [{ neverLooks: true }, /asked again for it, it answered/],
  [{ guesses: true }, /nothing was made, which it can't know/],
  [{ vagueRefusal: true }, /has to be an OperationError/],
  [{ removesByRef: true }, /the outside system has/],
  [{ forgetsRemoval: true }, /removing one while .* answered, want a refusal/],
  [{ reachesGone: true }, /reaching one that is gone/],
] as [InstanceBreaks, RegExp][])
  test(`checkResourceInstances catches one that breaks ${Object.keys(breaks)[0]}`, () =>
    assert.rejects(checkTickets(breaks), message));

test("a provider of instances alone declares them, and makes no workspace", async () => {
  const { instances } = referenceTickets();
  const ext = extension("tickets", { version: "0.1.0" }).resourceProvider(
    "tickets",
    { config: branchConfig, instances },
  );
  assert.deepEqual(ext.manifest.provides.resources, [
    { type: "tickets", modes: [], accesses: instances.accesses },
  ]);
  const h = await testHost(ext);
  const p = h.resourceProvider("tickets");
  const refuses = (code: string) => (err: unknown) =>
    err instanceof ProtocolError && err.code === code;
  await assert.rejects(p.acquire(owner, {}), refuses(Code.Unsupported));
  await assert.rejects(p.lookup(owner, "x"), refuses(Code.ResourceNotFound));
  assert.deepEqual(await p.reconcile(() => ({})), {
    active: 0,
    released: 0,
    removed: 0,
    retained: 0,
  });
  const one = { id: "oc-1", kind: "ticket", owner, config: { project: "ops" } };
  assert.deepEqual(await p.make(one), { ref: "ops-1" });
  assert.deepEqual(await p.reach(one, "read"), {
    handle: { ticket: "ops-1" },
    secrets: { key: "read-key" },
    note: "Send `key` with each request.",
  });
  // A grant whose config no longer fits says nothing of what it made.
  await assert.rejects(p.make({ ...one, config: {} }), refuses(Code.Invalid));
  const none = await testHost(resourceExtension(referenceResources()));
  await assert.rejects(
    none.resourceProvider("mem").make(one),
    refuses(Code.MethodNotFound),
  );
  assert.throws(
    () =>
      extension("x", { version: "0" }).resourceProvider("twice", {
        config: branchConfig,
        instances: {
          ...instances,
          accesses: [
            { name: "read", kind: "ticket" },
            { name: "read", kind: "log" },
          ],
        },
      }),
    /needs a name of its own/,
  );
});

test("the reference resource provider keeps the lease contract", async () => {
  const h = await testHost(resourceExtension(referenceResources()));
  for (const mode of ["fresh", "work", "shared"])
    await checkResourceProvider({
      provider: h.resourceProvider("mem"),
      config: {},
      mode,
      files: resourceFiles("v1"),
      ...(mode === "shared" ? {} : { goneVersion: "gone" }),
    });
});

test("providers that break the lease contract fail the check", async () => {
  const cases: [ResourceBreaks, RegExp, string?][] = [
    [{ freshEveryTime: true }, /made another lease/],
    [{ alwaysCreated: true }, /said the resource was created/],
    [
      { workWideFresh: true },
      /lookup of a fresh lease by another execution of its Work: answered/,
      "fresh",
    ],
    [{ anyOwner: true }, /lookup of a lease by another Work: answered/],
    [{ lookupCreates: true }, /lookup of a reference no lease has: answered/],
    [{ releasesRunning: true }, /reconcile released a running owner's lease/],
    [
      { driftingSnapshot: true },
      /acquiring again named the snapshot "v\d+" of a resource nothing changed/,
    ],
    [{ refreshBringsIn: true }, /refresh moved the resource from "v1" to "v2"/],
    [
      { refreshesAnyones: true },
      /refresh of a lease by another Work: answered/,
    ],
    [{ silentRefresh: true }, /doesn't say how to bring the newer version in/],
    [
      { blindLook: true },
      /refresh with look says the newest version is "v1", and without it "v2"/,
    ],
    [{ refusesLook: true }, /refresh with look: /],
    [
      { ignoresVersion: true },
      /acquire at a version that no longer exists: answered/,
    ],
    [{ leavesRefused: true }, /refused a version and left a resource/],
    [{ readsNewest: true }, /read answered .*at v2/],
    [{ readsAllOrNone: true }, /read of files: /],
    [{ readsNoDirectory: true }, /read of "rules\/" has undefined/],
    [{ readsGone: true }, /read of a version that no longer exists: answered/],
    [{ readMakes: true }, /acquire at a version that no longer exists: ans/],
  ];
  for (const [breaks, want, mode] of cases) {
    const h = await testHost(resourceExtension(referenceResources(breaks)));
    await assert.rejects(
      checkResourceProvider({
        provider: h.resourceProvider("mem"),
        config: {},
        files: resourceFiles("v1"),
        goneVersion: "gone",
        ...(mode ? { mode } : {}),
      }),
      want,
      JSON.stringify(breaks),
    );
  }
});

test("validate answers the resource config check kinds", async () => {
  const h = await testHost(resourceExtension(referenceResources()));
  const p = h.resourceProvider("mem");
  await h.validate("resource", "mem", { mode: "work" });
  await assert.rejects(
    h.validate("resource", "mem", { mode: "daily" }),
    (err) => {
      assert.ok(err instanceof ProtocolError);
      assert.equal(err.code, Code.Invalid);
      assert.equal(err.diagnostics[0]?.path, "/mode");
      return true;
    },
  );
  await assert.rejects(
    h.validate("resource", "mem", { mode: "shared", setup: ["make"] }),
    (err) =>
      err instanceof ProtocolError &&
      err.diagnostics[0]?.code === "shared_setup",
  );
  assert.equal(await p.modeDefault({ mode: "work" }), "work");
  assert.equal(await p.modeDefault({}), "");
  // A config that doesn't decode names no mode.
  assert.equal(await p.modeDefault({ mode: 3 }), "");
  await p.sandboxWorkspace({ mode: "work" });
  await assert.rejects(p.sandboxWorkspace({}, "shared"), (err) => {
    assert.ok(err instanceof ProtocolError);
    assert.equal(err.code, Code.Invalid);
    // The provider's reason is what the operator reads.
    assert.equal(
      err.detail,
      "a shared directory is outside the sandbox; use mode work",
    );
    return true;
  });
  await assert.rejects(p.sandboxWorkspace({ mode: 3 }), /doesn't match/);
  assert.equal(await p.needsSite({ remote: true }), true);
  assert.equal(await p.needsSite({}), false);
  // One that doesn't decode can't be made anywhere else either.
  assert.equal(await p.needsSite({ remote: "yes" }), true);
  // A type without the hooks names no mode, passes the sandbox check and needs no site.
  const plain = await testHost(
    extension("p", { version: "0" }).resourceProvider("plain", {
      modes: ["fresh"],
      acquire: () => ({ kind: "dir", ref: "r", data: {} }),
      lookup: () => ({ kind: "dir", ref: "r", data: {} }),
      reconcile: () => ({ active: 0, released: 0, removed: 0, retained: 0 }),
    }),
  );
  const pp = plain.resourceProvider("plain");
  assert.equal(await pp.modeDefault({ mode: "work" }), "");
  await pp.sandboxWorkspace({}, "shared");
  assert.equal(await pp.needsSite({}), false);
  await assert.rejects(
    pp.sweep(() => ({})),
    (err) => err instanceof ProtocolError && err.code === Code.MethodNotFound,
  );
  for (const call of [pp.unsaved(), pp.refresh(owner, {})])
    await assert.rejects(
      call,
      (err) => err instanceof ProtocolError && err.code === Code.MethodNotFound,
    );
});

test("a refresh is asked of the owner's lease, or of none yet", async () => {
  const h = await testHost(resourceExtension(referenceResources()));
  const p = h.resourceProvider("mem");
  assert.deepEqual(
    await p.refresh(owner, {}, { hostEnv: { CHANNEL: "-beta" } }),
    { snapshot: "v2-beta", latest: "v2-beta" },
  );
  const { ref } = (await p.acquire(owner, {}, { mode: "work" })).resource;
  assert.deepEqual(await p.refresh(owner, {}, { ref }), {
    snapshot: "v1",
    latest: "v2",
    next: "Copy it in.",
  });
  // A refusal in the provider's own words reaches the agent as it is.
  await assert.rejects(
    p.refresh(owner, { remote: true }),
    (err) =>
      err instanceof OperationError &&
      err.code === "offline" &&
      err.message === "the archive is closed",
  );
  await assert.rejects(
    p.refresh(owner, { mode: 3 }),
    (err) => err instanceof ProtocolError && err.code === Code.Invalid,
  );
});

test("an acquisition at a site runs its commands there, under its call", async () => {
  const ran: { site: string; argv: string[] }[] = [];
  const at =
    (id: string): TestSite =>
    (cmd) => {
      ran.push({ site: id, argv: cmd.argv });
      return { exitCode: 0, stdout: "ok" };
    };
  const spec = referenceResources();
  const h = await testHost(resourceExtension(spec), {
    sites: { m1: at("m1"), m2: at("m2") },
  });
  const got = await h
    .resourceProvider("mem")
    .acquire(owner, { remote: true }, { mode: "work", site: "m1" });
  assert.equal(got.resource.site, "m1");
  assert.equal(got.log, "made at m1: exit 0\n");
  assert.deepEqual(ran, [
    { site: "m1", argv: ["mkdir", "-p", `/ws/${got.resource.ref}`] },
  ]);
  // A look is given the launch's site too, under a call of its own.
  assert.deepEqual(
    await h
      .resourceProvider("mem")
      .refresh(
        owner,
        { remote: true },
        { ref: got.resource.ref, look: true, site: "m2" },
      ),
    { latest: "v2" },
  );
  assert.deepEqual(ran.at(-1), { site: "m2", argv: ["newest"] });
  // So is a read for a run that has nothing made.
  assert.deepEqual(
    await h
      .resourceProvider("mem")
      .read(
        owner,
        { remote: true },
        { version: "v1", files: ["RULES.md"], site: "m2" },
      ),
    { "RULES.md": "the rules at v1" },
  );
  assert.deepEqual(ran.at(-1), { site: "m2", argv: ["cat", "RULES.md"] });
  // Later, a site the host resolves for the type, with no call.
  let reached: Promise<unknown> | undefined;
  const resolving = await testHost(
    extension("mem", { version: "0" }).resourceProvider("mem", {
      ...spec,
      unsaved: (ctx) => {
        reached = ctx.site("m2").run({ argv: ["git", "status"] });
        return [];
      },
    }),
    { sites: { m2: at("m2") } },
  );
  await resolving.resourceProvider("mem").unsaved();
  assert.equal(((await reached) as { exitCode: number }).exitCode, 0);
  assert.deepEqual(ran.at(-1), { site: "m2", argv: ["git", "status"] });
  // A type declared without sites is given none, and site.run is refused for it.
  const unplaced = await testHost(
    extension("u", { version: "0" }).resourceProvider("plain", {
      modes: ["fresh"],
      acquire: (a, ctx) => {
        assert.equal(a.site, undefined);
        return ctx
          .site("m1")
          .run({ argv: ["true"] })
          .then(() => ({ kind: "dir", ref: "r", data: {} }));
      },
      lookup: () => ({ kind: "dir", ref: "r", data: {} }),
      reconcile: () => ({ active: 0, released: 0, removed: 0, retained: 0 }),
    }),
    { sites: { m1: at("m1") } },
  );
  await assert.rejects(
    unplaced.resourceProvider("plain").acquire(owner, {}, { site: "m1" }),
    (err) => err instanceof ProtocolError && err.code === Code.Unauthorized,
  );
});

test("an acquisition uses its site's store, and only one that has one", async () => {
  const ran: unknown[] = [];
  const text = (b: Uint8Array) => new TextDecoder().decode(b);
  const spec = {
    modes: ["fresh" as const],
    needsSite: () => true,
    acquire: async (a: ResourceAcquisition<unknown>) => {
      const kept = await a.site!.store?.run({
        key: "k",
        from: { argv: ["give"], env: ["A=1"] },
        to: { argv: ["take"], dir: "/ws" },
      });
      if (kept) {
        a.log(`from ${kept.from.exitCode} ${text(kept.from.stdout)}|`);
        a.log(`to ${kept.to?.exitCode} ${text(kept.to!.stdout)}`);
      }
      return { kind: "dir", ref: "r", data: {}, site: a.site!.id };
    },
    lookup: () => ({ kind: "dir", ref: "r", data: {} }),
    reconcile: () => ({ active: 0, released: 0, removed: 0, retained: 0 }),
  };
  const site: TestSite = (c) => {
    ran.push({ at: "site", argv: c.argv, dir: c.dir, stdin: text(c.stdin) });
    return { exitCode: 0, stdout: `took ${text(c.stdin)}` };
  };
  const h = await testHost(
    extension("s", { version: "0" }).resourceProvider("s", spec),
    {
      sites: { m1: site, m2: site },
      stores: {
        m1: (c) => {
          ran.push({ at: "store", key: c.key, argv: c.argv, env: c.env });
          return { exitCode: 0, stdout: "objects" };
        },
      },
    },
  );
  const p = h.resourceProvider("s");
  assert.equal(
    (await p.acquire(owner, {}, { site: "m1" })).log,
    "from 0 |to 0 took objects",
  );
  assert.deepEqual(ran, [
    { at: "store", key: "k", argv: ["give"], env: ["A=1"] },
    { at: "site", argv: ["take"], dir: "/ws", stdin: "objects" },
  ]);
  assert.equal((await p.acquire(owner, {}, { site: "m2" })).log, "");
});

test("what an acquisition says it is doing reaches the host in order, and no later", async () => {
  let late: ((doing: string) => void) | undefined;
  const h = await testHost(
    extension("s", { version: "0" }).resourceProvider("s", {
      modes: ["fresh"],
      acquire: (a) => {
        a.step("cloning the repository");
        a.step("running setup");
        late = a.step;
        return { kind: "dir", ref: "r", data: {} };
      },
      lookup: () => ({ kind: "dir", ref: "r", data: {} }),
      reconcile: () => ({ active: 0, released: 0, removed: 0, retained: 0 }),
    }),
  );
  const p = h.resourceProvider("s");
  const got = await p.acquire(owner, {});
  assert.deepEqual(got.steps, ["cloning the repository", "running setup"]);
  // Said once it is over, it is refused, which the provider never sees.
  late?.("too late");
  await p.lookup(owner, "r");
  assert.equal(got.steps.length, 2);
  // A provider that says nothing is none the worse for it.
  const quiet = await testHost(resourceExtension(referenceResources()));
  assert.deepEqual(
    (await quiet.resourceProvider("mem").acquire(owner, {})).steps,
    [],
  );
});

test("an acquisition reads another owner's status from the host, and no later", async () => {
  const holder = { ...owner, work_id: "w0", execution_id: "e0" };
  let late: ResourceStatusFn | undefined;
  const h = await testHost(
    extension("s", { version: "0" }).resourceProvider("s", {
      modes: ["shared"],
      acquire: async (a) => {
        late = a.status;
        const st = await a.status?.(holder);
        return {
          kind: "dir",
          ref: st?.executionDone ? "free" : "held",
          data: {},
        };
      },
      lookup: () => ({ kind: "dir", ref: "r", data: {} }),
      reconcile: () => ({ active: 0, released: 0, removed: 0, retained: 0 }),
    }),
  );
  const p = h.resourceProvider("s");
  const asked: string[] = [];
  for (const executionDone of [true, false]) {
    const got = await p.acquire(
      owner,
      {},
      {
        status: (o) => {
          asked.push(o.execution_id);
          return { known: true, executionDone };
        },
      },
    );
    assert.equal(got.resource.ref, executionDone ? "free" : "held");
  }
  assert.deepEqual(asked, ["e0", "e0"]);
  // Once the acquisition is over, or from a host that doesn't answer, it is refused.
  const refused = (err: unknown) =>
    err instanceof ProtocolError && err.code === Code.Conflict;
  await assert.rejects(async () => late?.(holder), refused);
  await assert.rejects(p.acquire(owner, {}), refused);
});

test("a failed setup answers the resource with setup_failed, and refusals cross with their codes", async () => {
  const h = await testHost(resourceExtension(referenceResources()));
  const p = h.resourceProvider("mem");
  const failed = await p.acquire(owner, { setup: ["false"] });
  assert.equal(failed.setupFailed, true);
  assert.equal(failed.resource.dir, `/ws/${failed.resource.ref}`);
  assert.equal(failed.log, "ran false\n");
  await assert.rejects(
    p.acquire(owner, {}, { mode: "daily" }),
    (err) => err instanceof ProtocolError && err.code === Code.Unsupported,
  );
  // A stored config that no longer matches acquires nothing.
  await assert.rejects(
    p.acquire(owner, { mode: 7 }),
    (err) => err instanceof ProtocolError && err.code === Code.Invalid,
  );
  const thrown = await testHost(
    extension("x", { version: "0" }).resourceProvider("x", {
      modes: ["fresh"],
      acquire: () => {
        throw new ProtocolError(Code.ResourceExhausted, "free 2 GiB under /ws");
      },
      lookup: () => {
        throw new Error("the disk said something secret");
      },
      reconcile: () => ({ active: 0, released: 0, removed: 0, retained: 0 }),
    }),
  );
  await assert.rejects(
    thrown.resourceProvider("x").acquire(owner, {}),
    (err) => {
      assert.ok(err instanceof ProtocolError);
      assert.equal(err.code, Code.ResourceExhausted);
      assert.equal(err.detail, "free 2 GiB under /ws");
      return true;
    },
  );
  const away = await testHost(
    extension("x", { version: "0" }).resourceProvider("x", {
      modes: ["fresh"],
      acquire: () => {
        throw new OutageError("git.example.com", "HTTP 503");
      },
      lookup: () => {
        throw new ProtocolError(Code.ResourceNotFound);
      },
      reconcile: () => ({ active: 0, released: 0, removed: 0, retained: 0 }),
    }),
  );
  await assert.rejects(away.resourceProvider("x").acquire(owner, {}), (err) => {
    assert.ok(err instanceof OutageError);
    assert.equal(err.code, Code.ServiceUnavailable);
    assert.equal(err.service, "git.example.com");
    assert.equal(err.detail, "HTTP 503");
    return true;
  });
  await assert.rejects(
    thrown.resourceProvider("x").lookup(owner, "r"),
    (err) => {
      assert.ok(err instanceof ProtocolError);
      assert.equal(err.code, Code.Internal);
      assert.doesNotMatch(err.message, /secret/);
      return true;
    },
  );
});

test("reconcile and sweep read owner status from the host while they run", async () => {
  const spec = referenceResources();
  const h = await testHost(resourceExtension(spec));
  const p = h.resourceProvider("mem");
  const a = await p.acquire(owner, {}, { mode: "work" });
  await p.acquire(
    { ...owner, work_id: "w2", execution_id: "e2" },
    {},
    { mode: "work" },
  );
  assert.deepEqual(await p.unsaved(), [
    {
      ref: a.resource.ref,
      mode: "work",
      path: `/ws/${a.resource.ref}`,
      kept: "uncommitted",
    },
    { ref: "lease-2", mode: "work", path: "/ws/lease-2", kept: "uncommitted" },
  ]);
  const report = await p.reconcile((o) =>
    o.work_id === "w1" ? { known: true, workDone: true } : { known: true },
  );
  assert.deepEqual(report, { active: 1, released: 1, removed: 0, retained: 0 });
  const swept = await p.sweep(() => ({}));
  assert.deepEqual(swept, {
    removed: [{ ref: "lease-2", mode: "work", spare: "owner_unknown" }],
  });
  assert.equal(spec.leases.size, 0);
  // provider.owner_status quoting no pass in progress is refused.
  const stale = await testHost(
    extension("s", { version: "0" }).resourceProvider("s", {
      modes: ["fresh"],
      acquire: async (_a, ctx) => {
        await ctx.host.call(
          "provider.owner_status",
          { reconcile: "nope", owner },
          t.any(),
        );
        return { kind: "dir", ref: "r", data: {} };
      },
      lookup: () => ({ kind: "dir", ref: "r", data: {} }),
      reconcile: () => ({
        active: 0,
        released: 0,
        removed: 0,
        retained: 1,
        attention: [
          {
            ref: "r",
            mode: "fresh",
            state: "retained",
            retainUntil: new Date("2026-11-01T00:00:00Z"),
          },
        ],
        lost: [
          {
            owner,
            ref: "r",
            mode: "fresh",
            site: "pool/m1",
            reason: "unpushed",
            summary: "lost 1 unpushed commit",
          },
        ],
        gone: ["pool/m1"],
        unsettled: [{ owner, ref: "r2", site: "pool/m2", cause: "no answer" }],
        // The pass failed for another lease; the loss crosses all the same.
        failed: true,
      }),
    }),
  );
  await assert.rejects(stale.resourceProvider("s").acquire(owner, {}));
  assert.deepEqual(await stale.resourceProvider("s").reconcile(() => ({})), {
    active: 0,
    released: 0,
    removed: 0,
    retained: 1,
    attention: [
      {
        ref: "r",
        mode: "fresh",
        state: "retained",
        retain_until: "2026-11-01T00:00:00.000Z",
      },
    ],
    lost: [
      {
        owner,
        ref: "r",
        mode: "fresh",
        site: "pool/m1",
        reason: "unpushed",
        summary: "lost 1 unpushed commit",
      },
    ],
    gone: ["pool/m1"],
    unsettled: [{ owner, ref: "r2", site: "pool/m2", cause: "no answer" }],
    failed: true,
  });
});

// Sandbox providers.

const sandboxConfig = t.object({ write: t.array(t.string()) });

type SandboxBreaks = {
  /** Plans a need outside its policy instead of denying it. */
  widens?: boolean;
  /** Adopts any plan. */
  adoptsAnything?: boolean;
};

/** The reference sandbox: its policy is the directories it lets a launch write. */
function referenceSandbox(
  breaks: SandboxBreaks = {},
): SandboxProviderSpec<typeof sandboxConfig> {
  const made = new Set<string>();
  return {
    config: sandboxConfig,
    validate: (c) => {
      for (const [i, w] of c.write.entries())
        if (!w.startsWith("/"))
          throw new ConfigError(
            `/write/${i}`,
            "relative",
            "a writable path is absolute",
          );
    },
    plan: (r) => {
      const allowed = [...r.config.write, r.paths.workspace ?? ""].filter(
        Boolean,
      );
      for (const w of r.needs.write ?? [])
        if (
          !breaks.widens &&
          !allowed.some((a) => w === a || w.startsWith(`${a}/`))
        )
          throw new ProtocolError(
            Code.SandboxDenied,
            "a write outside the policy",
          );
      const id = `plan-${made.size + 1}`;
      made.add(id);
      return {
        argv: ["/usr/bin/env", "-i", "--", ...(r.launch.argv ?? [])],
        signals: "term",
        summary: `writes ${allowed.join(", ")}`,
        data: { schema: "fence.plan.v1", data: { id, write: allowed } },
      };
    },
    adopt: (r) => {
      const id = (r.plan.data?.data as { id?: string } | undefined)?.id ?? "";
      if (!breaks.adoptsAnything && !made.has(id))
        throw new ProtocolError(
          Code.NotAdoptable,
          "not a plan this sandbox made",
        );
    },
  };
}

test("a sandbox's warnings cross when asked for, and never refuse a policy", async () => {
  const warned = async (type: string, config: unknown, warnings = true) => {
    const h = await testHost(
      extension("cage", { version: "0" })
        .sandboxProvider("warned", {
          ...referenceSandbox(),
          warnings: (c) =>
            c.write.flatMap((w, i) =>
              w === "/link" ? [`write/${i} is a symbolic link`] : [],
            ),
        })
        .sandboxProvider("broken", {
          ...referenceSandbox(),
          warnings: () => Promise.reject(new Error("ENOENT")),
        })
        .sandboxProvider("plain", referenceSandbox()),
    );
    return h.call("validate", { kind: "sandbox", type, config, warnings });
  };
  assert.deepEqual(await warned("warned", { write: ["/tmp", "/link"] }), {
    warnings: ["write/1 is a symbolic link"],
  });
  assert.deepEqual(await warned("warned", { write: ["/tmp"] }), {});
  assert.deepEqual(await warned("plain", { write: ["/link"] }), {});
  await assert.rejects(warned("warned", { write: ["/link", "relative"] }));
  // Asked only whether the policy is valid, as when a daemon loads its config,
  // it never looks for warnings, so failing to can't refuse the policy.
  assert.deepEqual(await warned("warned", { write: ["/link"] }, false), {});
  assert.deepEqual(await warned("broken", { write: ["/tmp"] }, false), {});
  await assert.rejects(warned("broken", { write: ["/tmp"] }));
});

test("a sandbox answers which launch needs its policy could never satisfy", async () => {
  const h = await testHost(
    extension("cage", { version: "0" })
      .sandboxProvider("says", {
        ...referenceSandbox(),
        shortfall: (c, needs) =>
          (needs.write ?? [])
            .filter((w) => !c.write.includes(w))
            .map((w) => `write ${w}`),
      })
      .sandboxProvider("plain", referenceSandbox()),
  );
  const short = (type: string) =>
    h.call("validate", {
      kind: "sandbox",
      type,
      config: { write: ["/tmp"] },
      needs: { write: ["/tmp", "/srv"] },
    });
  assert.deepEqual(await short("says"), { shortfall: ["write /srv"] });
  assert.deepEqual(await short("plain"), {});
});

const sandboxFixture = {
  policy: { config: { write: ["/tmp/out"] }, paths: { workspace: "/ws/1" } },
  needs: { write: ["/ws/1/build", "/tmp/out"] },
  launch: { argv: ["make"], dir: "/ws/1" },
  denied: { write: ["/etc"] },
};

test("the reference sandbox keeps the sandbox contract", async () => {
  const h = await testHost(
    extension("fence", { version: "0" }).sandboxProvider(
      "fence",
      referenceSandbox(),
    ),
  );
  const p = h.sandboxProvider("fence");
  await checkSandboxProvider({ provider: p, ...sandboxFixture });
  const plan = await p.plan(
    owner,
    sandboxFixture.policy,
    sandboxFixture.needs,
    sandboxFixture.launch,
  );
  assert.deepEqual(plan.argv, ["/usr/bin/env", "-i", "--", "make"]);
  assert.equal(plan.digest, sandboxDigest(plan.argv ?? [], plan.data));
  await p.adopt(plan, 10, 11);
});

test("sandboxes that widen their policy or adopt any plan fail the check", async () => {
  const cases: [SandboxBreaks, RegExp][] = [
    [{ widens: true }, /plan with a need outside the policy: answered/],
    [
      { adoptsAnything: true },
      /adopt of a plan the provider never made: answered/,
    ],
  ];
  for (const [breaks, want] of cases) {
    const h = await testHost(
      extension("fence", { version: "0" }).sandboxProvider(
        "fence",
        referenceSandbox(breaks),
      ),
    );
    await assert.rejects(
      checkSandboxProvider({
        provider: h.sandboxProvider("fence"),
        ...sandboxFixture,
      }),
      want,
    );
  }
});

test("a sandbox's config is checked, and a stored one that no longer matches runs nothing", async () => {
  const h = await testHost(
    extension("fence", { version: "0" }).sandboxProvider(
      "fence",
      referenceSandbox(),
    ),
  );
  await h.validate("sandbox", "fence", { write: ["/tmp"] });
  await assert.rejects(
    h.validate("sandbox", "fence", { write: ["tmp"] }),
    (err) =>
      err instanceof ProtocolError && err.diagnostics[0]?.path === "/write/0",
  );
  await assert.rejects(
    h.validate("sandbox", "fence", {}),
    (err) => err instanceof ProtocolError && err.code === Code.Invalid,
  );
  await assert.rejects(
    h
      .sandboxProvider("fence")
      .plan(owner, { config: { write: "/tmp" } }, {}, { argv: ["true"] }),
    (err) =>
      err instanceof ProtocolError && err.code === Code.SandboxUnavailable,
  );
  const empty = await testHost(
    extension("e", { version: "0" }).sandboxProvider("e", {
      plan: () => ({ argv: [] }),
      adopt: () => {},
    }),
  );
  await assert.rejects(
    empty
      .sandboxProvider("e")
      .plan(owner, { config: {} }, {}, { argv: ["true"] }),
    (err) =>
      err instanceof ProtocolError && err.code === Code.SandboxUnavailable,
  );
});

// Tunnel providers.

const tunnelConfig = t.object({
  bind: t.optional(t.string()),
  user: t.optional(t.string()),
});

type TunnelBreaks = {
  /** Publishes its URL with credentials in it. */
  credentials?: boolean;
  /** Relays to another address than the host's. */
  elsewhere?: string;
  /** Accepts any config. */
  lenient?: boolean;
};

/** The reference tunnel: a TCP relay on loopback to the listener's address. */
function referenceTunnel(
  breaks: TunnelBreaks = {},
  ended?: () => void,
): TunnelProviderSpec<typeof tunnelConfig> {
  return {
    config: breaks.lenient ? undefined : tunnelConfig,
    validate: (c) => {
      if (!breaks.lenient && c.bind !== undefined && !c.bind.startsWith("127."))
        throw new ConfigError(
          "/bind",
          "not_loopback",
          "the relay listens on loopback",
        );
    },
    run: async (r, publish, ctx) => {
      if (r.config.user === "nobody")
        throw new TunnelConfigError("no such user");
      const [host, port] = (breaks.elsewhere ?? r.addr).split(":");
      const relay: Server = createServer((sock) => {
        const up = connect(Number(port), host!);
        sock.pipe(up).pipe(sock);
        up.on("error", () => sock.destroy());
        sock.on("error", () => up.destroy());
      });
      await new Promise<void>((resolve) =>
        relay.listen(0, "127.0.0.1", () => resolve()),
      );
      const at = (relay.address() as AddressInfo).port;
      await publish(
        breaks.credentials
          ? `http://u:p@127.0.0.1:${at}`
          : `http://127.0.0.1:${at}`,
      );
      await new Promise<void>((resolve) => {
        if (ctx.signal.aborted) resolve();
        ctx.signal.addEventListener("abort", () => resolve(), { once: true });
      });
      await new Promise<void>((resolve) => relay.close(() => resolve()));
      ended?.();
    },
  };
}

test("the reference tunnel keeps the tunnel contract, and stops when the host lets it go", async () => {
  let stopped = false;
  const h = await testHost(
    extension("relay", { version: "0" }).tunnelProvider(
      "relay",
      referenceTunnel({}, () => {
        stopped = true;
      }),
    ),
  );
  const p = h.tunnelProvider("relay");
  await checkTunnelProvider({
    provider: p,
    config: {},
    refused: { bind: "0.0.0.0:80" },
    reachable: true,
  });
  // stop cancels the call; the run's signal aborts and it closes the relay.
  for (let i = 0; i < 100 && !stopped; i++)
    await new Promise((r) => setImmediate(r));
  assert.equal(stopped, true);
});

test("tunnels that publish credentials, relay elsewhere or accept any config fail the check", async () => {
  const other = createHTTPServer((_req, res) => res.end("somewhere else"));
  await new Promise<void>((resolve) =>
    other.listen(0, "127.0.0.1", () => resolve()),
  );
  const elsewhere = `127.0.0.1:${(other.address() as AddressInfo).port}`;
  try {
    const cases: [TunnelBreaks, RegExp][] = [
      [{ credentials: true }, /the run's URL: Error: the host refused the URL/],
      [{ elsewhere }, /reached "somewhere else"/],
      [{ lenient: true }, /validate of the refused config: answered/],
    ];
    for (const [breaks, want] of cases) {
      const h = await testHost(
        extension("relay", { version: "0" }).tunnelProvider(
          "relay",
          referenceTunnel(breaks),
        ),
      );
      await assert.rejects(
        checkTunnelProvider({
          provider: h.tunnelProvider("relay"),
          config: {},
          refused: { bind: "0.0.0.0:80" },
          reachable: true,
        }),
        want,
        JSON.stringify(breaks),
      );
    }
  } finally {
    other.closeAllConnections();
    await new Promise<void>((resolve) => other.close(() => resolve()));
  }
});

test("a tunnel config the provider can't run with ends the run as invalid", async () => {
  const h = await testHost(
    extension("relay", { version: "0" }).tunnelProvider(
      "relay",
      referenceTunnel(),
    ),
  );
  const p = h.tunnelProvider("relay");
  const ended = await p.start("127.0.0.1:1", { user: "nobody" }).ended;
  assert.equal(ended.stopped, false);
  assert.ok(ended.error instanceof ProtocolError);
  assert.equal(ended.error.code, Code.Invalid);
  assert.equal(ended.error.detail, "no such user");
  // A run that returns before the host lets it go has ended on its own.
  const quits = await testHost(
    extension("q", { version: "0" }).tunnelProvider("q", {
      run: async (_r, publish) => {
        await publish("https://q.example/hooks");
      },
    }),
  );
  const run = quits.tunnelProvider("q").start("127.0.0.1:1", {});
  assert.equal(await run.next(), "https://q.example/hooks");
  assert.deepEqual(await run.ended, { stopped: false });
});

test("a resource call's context carries the type's state directory from initialize", async () => {
  const ext = () =>
    extension("d", { version: "0" }).resourceProvider("d", {
      modes: ["fresh"],
      acquire: (_a, ctx) => ({
        kind: "dir",
        ref: "r",
        dir: `${ctx.dir}|${ctx.stateDir}`,
        data: {},
      }),
      lookup: () => ({ kind: "dir", ref: "r", data: {} }),
      reconcile: () => ({ active: 0, released: 0, removed: 0, retained: 0 }),
    });
  const named = await testHost(ext(), {
    stateDir: "/st",
    resourceDirs: { d: "/st/own" },
  });
  assert.equal(
    (await named.resourceProvider("d").acquire(owner, {})).resource.dir,
    "/st/own|/st",
  );
  const defaulted = await testHost(ext(), { stateDir: "/st" });
  assert.equal(
    (await defaulted.resourceProvider("d").acquire(owner, {})).resource.dir,
    "/st/resources/d|/st",
  );
});
