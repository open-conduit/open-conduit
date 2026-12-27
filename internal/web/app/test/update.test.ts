// static/update.js: the Update page stays open while the daemon restarts,
// whatever a reverse proxy answers meanwhile. It runs as the page runs it,
// against a stand-in for the page, the clock and the server.

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { runInNewContext } from "node:vm";

const script = readFileSync(
  new URL("../../static/update.js", import.meta.url),
  "utf8",
);

type Answer = { status: number; type?: string; json?: unknown } | "refused";
const view = (running: string, state: string): Answer => ({
  status: 200,
  json: { running, state },
});
const gateway: Answer = { status: 504 }; // the proxy's own error page
const signIn: Answer = { status: 0, type: "opaqueredirect" };

class Page {
  loaded: string[] = [];
  posted = 0; // as a page, by the browser
  asked: string[] = [];
  now = 0;
  private answers: Answer[] = [];
  private timers: (() => unknown)[] = [];
  private submitted: (e: { preventDefault(): void }) => unknown = () => {};
  private states: { hidden: boolean; dataset: { state: string } }[];
  private late = { hidden: true };

  constructor(state: "ready" | "restarting") {
    this.states = ["installing", "restarting", "ready"].map((s) => ({
      hidden: s !== state,
      dataset: { state: s },
    }));
    const form = {
      addEventListener: (_: string, f: typeof this.submitted) => {
        this.submitted = f;
      },
      submit: () => this.posted++,
    };
    const root = {
      dataset: { update: "1.0.0" },
      hasAttribute: () => state === "restarting",
      querySelector: () => (state === "ready" ? form : null),
      querySelectorAll: (q: string) =>
        q === "[data-late]" ? [this.late] : this.states,
    };
    runInNewContext(script, {
      document: { querySelector: () => root },
      location: { replace: (to: string) => this.loaded.push(to) },
      Date: { now: () => this.now },
      setTimeout: (f: () => unknown) => this.timers.push(f),
      AbortSignal,
      URLSearchParams,
      FormData: class {
        *[Symbol.iterator]() {
          yield ["version", "1.0.0"];
        }
      },
      fetch: async (url: string, o: { method?: string; redirect: string }) => {
        assert.equal(o.redirect, "manual");
        this.asked.push(`${o.method ?? "GET"} ${url}`);
        const a = this.answers.shift();
        assert.ok(a, "asked again after it was over");
        if (a === "refused") throw new TypeError("Failed to fetch");
        return {
          type: a.type ?? "basic",
          status: a.status,
          ok: a.status === 200,
          headers: new Headers({
            "Content-Type": a.json ? "application/json" : "text/html",
          }),
          json: async () => a.json,
        };
      },
    });
  }

  get shows() {
    return this.states.filter((s) => !s.hidden).map((s) => s.dataset.state);
  }
  get saysLate() {
    return !this.late.hidden;
  }
  get waiting() {
    return this.timers.length > 0;
  }
  async submit(answer: Answer) {
    this.answers.push(answer);
    let kept = false;
    await this.submitted({ preventDefault: () => (kept = true) });
    assert.ok(kept, "the browser left the page");
  }
  // hears runs the next ask, some time later, with what it is answered.
  async hears(answer: Answer, after = 2000) {
    this.now += after;
    this.answers.push(answer);
    const f = this.timers.shift();
    assert.ok(f, "no longer waiting");
    await f();
  }
}

test("an update waits through the proxy's errors for the new version", async () => {
  const p = new Page("ready");
  await p.submit(view("", "restarting"));
  assert.deepEqual(p.shows, ["restarting"]);
  await p.hears(view("0.9.0", "restarting")); // not stopped yet
  for (const down of [gateway, "refused", { status: 502 }, view("", "")])
    await p.hears(down as Answer);
  assert.deepEqual(p.loaded, []);
  await p.hears(view("1.0.0", ""));
  assert.deepEqual(p.loaded, ["/update"]);
  assert.ok(!p.waiting);
  assert.equal(p.asked[0], "POST /update?format=json");
  assert.equal(p.asked[1], "GET /update?format=json");
});

test("an install the proxy gave up on is followed to its end", async () => {
  const p = new Page("ready");
  await p.submit(gateway);
  assert.deepEqual(p.shows, ["installing"]);
  await p.hears(view("0.9.0", "installing"));
  await p.hears(view("0.9.0", "restarting"));
  assert.deepEqual(p.shows, ["restarting"]);
  await p.hears(view("1.0.0", ""));
  assert.deepEqual(p.loaded, ["/update"]);
});

test("an update that is over without a restart loads the page that says so", async () => {
  const direct = new Page("ready");
  await direct.submit(view("", ""));
  assert.deepEqual(direct.loaded, ["/update"]);
  assert.ok(!direct.waiting);
  const lost = new Page("ready");
  await lost.submit(gateway);
  await lost.hears(view("0.9.0", ""));
  assert.deepEqual(lost.loaded, ["/update"]);
});

test("a refused form is posted as a page, which says why", async () => {
  const p = new Page("ready");
  await p.submit({ status: 403 });
  assert.equal(p.posted, 1);
  assert.ok(!p.waiting);
});

test("a person who has to sign in again is sent to", async () => {
  for (const a of [signIn, { status: 401 }]) {
    const p = new Page("restarting");
    await p.hears(a);
    assert.deepEqual(p.loaded, ["/update"]);
    assert.ok(!p.waiting);
  }
});

test("a page opened during the restart waits too, and says when it is long", async () => {
  const p = new Page("restarting");
  await p.hears(gateway);
  assert.ok(!p.saysLate);
  await p.hears(gateway, 120_000);
  assert.ok(p.saysLate);
  assert.ok(p.waiting); // it still carries on by itself
  await p.hears(view("1.0.0", ""));
  assert.deepEqual(p.loaded, ["/update"]);
});

test("a long install isn't late while the view answers", async () => {
  const p = new Page("ready");
  await p.submit(gateway);
  await p.hears(view("0.9.0", "installing"), 200_000);
  assert.ok(!p.saysLate);
});
