// Draws each page from the data the Go server sends for it (test/data, which
// viewdata_test.go writes).
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";
import { build } from "esbuild";
import { unanswered } from "../src/page.ts";
import type { List, Panel, View } from "../src/types.ts";
import {
  ago,
  clock,
  count,
  long,
  missed,
  share,
  spell,
  tally,
  unreadWork,
} from "../src/words.ts";

const bundle = await build({
  absWorkingDir: `${import.meta.dirname}/..`,
  stdin: {
    contents: `import { renderToStaticMarkup } from "react-dom/server";
      import { App } from "./src/app.tsx";
      export { panelKey } from "./src/parts.tsx";
      export const draw = (view) => renderToStaticMarkup(<App first={view} />);`,
    loader: "tsx",
    resolveDir: `${import.meta.dirname}/..`,
  },
  bundle: true,
  format: "esm",
  platform: "node",
  jsx: "automatic",
  banner: {
    js: `import { createRequire } from "node:module"; const require = createRequire("${import.meta.url}");`,
  },
  write: false,
});
const { draw, panelKey } = (await import(
  `data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0]!.contents).toString("base64")}`
)) as { draw(view: View): string; panelKey(p: Panel, asked?: string): string };

async function page(name: string, url = "/"): Promise<string> {
  const view = JSON.parse(
    await readFile(new URL(`data/${name}.json`, import.meta.url), "utf8"),
  ) as View;
  globalThis.location = new URL(url, "http://127.0.0.1") as unknown as Location;
  return draw(view);
}
const text = (html: string) =>
  html
    .replace(/<[^>]*>/g, " ")
    .replace(/&#x27;/g, "'")
    .replace(/\s+/g, " ");
const has = (html: string, ...wants: string[]) => {
  for (const w of wants)
    assert.ok(html.includes(w), `lacks ${JSON.stringify(w)}:\n${html}`);
};

test("the list groups Work and says how much of it is running", async () => {
  const html = await page("list");
  has(
    text(html),
    "14h open, 1h 29m run",
    "Waiting for review of PR #221",
    "Total: open",
  );
  has(html, "<code>date</code>", 'href="/work?id=w-ask"');
  assert.ok(!text(html).includes("Show the VAT number"));
});

test("an empty list says nothing matches only when somebody filtered it", async () => {
  // Everything has finished, and nobody chose a filter.
  let html = await page("allfinished");
  has(text(html), "Nothing is open 3 have finished. Show finished");
  has(html, '<a href="/?g=closed" class="btn">Show finished</a>');
  assert.ok(!text(html).includes("Nothing matches"));

  html = await page("nomatch", "/?q=nothing");
  has(text(html), "Nothing matches", "The filters exclude everything.");
  has(html, '<a href="/" class="btn">Clear filters</a>');
  assert.ok(!text(html).includes("Show every state"));

  const view = JSON.parse(
    await readFile(new URL("data/nomatch.json", import.meta.url), "utf8"),
  ) as View;
  const drawn = (list: Partial<List>) =>
    text(draw({ ...view, list: { ...view.list!, ...list } }));
  has(
    drawn({ faceted: 1, closed: 1 }),
    "Nothing matches 1 Work item matches the filters, but it isn't open. Clear filters Show every state",
  );
  has(
    drawn({ faceted: 3, closed: 3, state: "needs you" }),
    "3 Work items match the filters, but none need you.",
  );
  // Another state with nothing in it, with no filter.
  const none = { empty: "nostate", tokens: undefined };
  has(
    drawn({ ...none, state: "running", faceted: 4, closed: 1 }),
    "Nothing is running 3 are open and 1 has finished. Show every state",
  );
  has(
    drawn({ ...none, state: "finished", faceted: 1, closed: 0 }),
    "Nothing has finished 1 is open. Show every state",
  );
});

test("Work that couldn't be read is never said not to be there", async () => {
  const html = await page("finishedunread", "/?g=closed");
  has(text(html), "no answer", "Finished Work could not be read Try again");
  // A count of what couldn't be read isn't known, so its tab has none.
  has(html, ">Finished</a>", "Open <span>0</span>");

  const view = JSON.parse(
    await readFile(
      new URL("data/finishedunread.json", import.meta.url),
      "utf8",
    ),
  ) as View;
  const drawn = (list: Partial<List>) =>
    text(draw({ ...view, list: { ...view.list!, ...list } }));
  const seen = [text(html)];
  const says = (list: Partial<List>, want: string) => {
    const got = drawn(list);
    has(got, want);
    seen.push(got);
  };
  says(
    { empty: "nostate", state: "open" },
    "Nothing is open Finished Work could not be read. Try again",
  );
  says(
    { empty: "nostate", state: "running", faceted: 3 },
    "Nothing is running 3 are open. Finished Work could not be read. Try again Show every state",
  );
  says(
    { empty: "nomatch", state: "open" },
    "Nothing matches No open Work matches the filters. Finished Work could not be read. Try again Clear filters",
  );
  says(
    { empty: "nomatch", state: "running", faceted: 1 },
    "1 Work item matches the filters, but it isn't running. Finished Work could not be read. Try again",
  );
  for (const got of seen)
    assert.ok(!/No Work yet|has finished|exclude everything/.test(got), got);

  // The other way round, finished Work is what was read.
  has(
    drawn({ empty: "nostate", state: "finished", unread: "open" }),
    "Nothing has finished Open Work could not be read. Try again",
  );
  has(
    drawn({ empty: "nomatch", state: "finished", unread: "open" }),
    "No finished Work matches the filters. Open Work could not be read.",
  );
  has(drawn({ unread: "all" }), "Work could not be read Try again");
  has(drawn({ empty: "nowork", unread: undefined }), "No Work yet");
});

test("Needs you asks the question with a form the server takes", async () => {
  const html = await page("needs", "/attention");
  has(
    html,
    'action="/actions"',
    'name="csrf" value="csrf"',
    'name="work" value="w-ask"',
    'value="Warn for one release first"',
  );
  has(
    text(html),
    "Remove the old checkout now, or warn first?",
    "HTTP 401: incorrect API key",
    "Not before the sale ends",
  );
});

test("Needs you shows the Work list's tabs when it is one of them", async () => {
  const read = async (name: string) =>
    JSON.parse(
      await readFile(new URL(`data/${name}.json`, import.meta.url), "utf8"),
    ) as View;
  const view = await read("needs");
  globalThis.location = new URL(
    "http://127.0.0.1/attention",
  ) as unknown as Location;
  assert.ok(!draw(view).includes('aria-label="State"'));
  view.needs!.tabs = (await read("list")).list!.tabs;
  has(draw(view), 'aria-label="State"', 'href="/?g=closed"');
});

test("Needs you is all clear only when open Work could be read", async () => {
  const read = async (name: string) =>
    JSON.parse(
      await readFile(new URL(`data/${name}.json`, import.meta.url), "utf8"),
    ) as View;
  const unread = "Open Work could not be read Try again";
  const view = await read("needsunread");
  const { tabs } = (await read("list")).list!;
  // On its own page, then as a tab of the Work list.
  for (const at of [undefined, tabs]) {
    view.needs!.tabs = at;
    globalThis.location = new URL(
      "http://127.0.0.1/attention",
    ) as unknown as Location;
    const html = text(draw(view));
    has(html, "no answer", unread);
    assert.ok(!html.includes("All clear"));

    const clear = structuredClone(view);
    delete clear.error;
    delete clear.needs!.unread;
    has(text(draw(clear)), "All clear");
    assert.ok(!text(draw(clear)).includes("could not be read"));
  }
  // What was read before the rest failed is listed with it.
  const some = await read("needs");
  some.needs!.unread = true;
  has(text(draw(some)), "Remove the old checkout now, or warn first?", unread);
});

test("no tab of the Work list adds anything above the tabs", async () => {
  const read = async (name: string) =>
    JSON.parse(
      await readFile(new URL(`data/${name}.json`, import.meta.url), "utf8"),
    ) as View;
  globalThis.location = new URL("http://127.0.0.1/") as unknown as Location;
  // What is drawn above the tabs, whatever the title says.
  const above = (view: View) => {
    const [head, rest] = draw(view).split(
      '<nav class="tabs2" aria-label="State"',
    );
    assert.ok(rest, "no tabs");
    return head!.replace(/<h1>[^<]*<\/h1>/, "<h1></h1>");
  };
  const list = await read("list");
  const full = await read("needs");
  const clear = structuredClone(full);
  Object.assign(clear.needs!, { decisions: [], asks: [], repairs: [] });
  has(draw(clear), "All clear", "View Work");
  for (const start of [true, false]) {
    list.list!.start = start;
    const want = above(list);
    assert.equal(want.includes("Start Work"), start);
    for (const view of [full, clear]) {
      Object.assign(view.needs!, { tabs: list.list!.tabs, start });
      assert.equal(above(view), want);
    }
    const waiting = await read("list");
    Object.assign(waiting.list!, { start, waiting: list.list!.tabs });
    assert.equal(above(waiting), want);
  }
  // The Open tab is already the way back to the list.
  assert.ok(!draw(clear).includes("View Work"));
});

test("a Work's page leads with what was asked, what came of it and what is next", async () => {
  const seen = text(await page("waiting", "/work?id=w-wait"));
  const order = [
    "What was asked",
    "Priya opened issue #214",
    "What came of it",
    "The agent commented on PR #221",
    "Done: the PDF and the email both use",
    "What happens next",
    "Waiting for review of PR #221",
    "Any of these starts it again",
    "Conversation",
    "The agent opened PR #221",
    "Waited 2 hours for checks on PR #221",
    "Checks failed on PR #221: test",
    "Tom asked for changes to PR #221",
    "Send a message",
    "Agents ran 1h 29m of 14h, in 3 turns.",
  ];
  let at = -1;
  for (const want of order) {
    const i = seen.indexOf(want, at + 1);
    assert.ok(i > at, `${want} is missing or out of order:\n${seen}`);
    at = i;
  }
  // Told once, though its source reported it again after a push.
  assert.equal(seen.split("The agent opened PR #221").length, 2);
  // An event nobody describes and that started nothing is in Events alone.
  assert.ok(!seen.includes("GitHub push"));
  has(
    text(await page("waiting", "/work?id=w-wait&tab=events")),
    "github.checks.failed",
    "github.push",
    "mentions : not a comment",
  );
});

test("what people wrote is shown, never run", async () => {
  const html = await page("waiting", "/work?id=w-wait");
  has(html, "&lt;b&gt;email&lt;/b&gt;");
  assert.ok(!html.includes("<b>email"));
});

test("an answer in Slack leads, and a failure on the way says it didn't matter", async () => {
  const html = await page("idle", "/work?id=w-idle");
  const seen = text(html);
  has(
    seen,
    "Alice wrote in Slack",
    "The agent replied in Slack",
    "Pick CSV",
    "The agent ran for 20s and failed.",
    "The container was unavailable",
    "It was tried again 2 minutes later, and that run finished.",
    "Agents ran 1m of 11 days, in 2 turns.",
  );
  assert.ok(seen.indexOf("Pick CSV") < seen.indexOf("What happens next"));
  assert.ok(!seen.includes("Tried again after"));
  has(html, 'action="/work/message"', 'name="work" value="w-idle"');
});

test("an answer handed back as a result is what came of the Work", async () => {
  const html = await page("answered", "/work?id=w-answer");
  const seen = text(html);
  const came = seen.slice(
    seen.indexOf("What came of it"),
    seen.indexOf("What happens next"),
  );
  has(
    came,
    "Triaged the export timeout as a regression and drafted a reply.",
    "High priority : exports over 10,000 rows",
    "I will write again when the fix is out.",
    "Show all",
  );
  assert.ok(came.indexOf("Triaged") < came.indexOf("High priority"), came);
  has(html, "<strong>Orders</strong>", "&lt;b&gt;totals&lt;/b&gt;");
  assert.ok(!html.includes("<b>totals"));
  // The run keeps it too, for when a later one says something else.
  has(seen.slice(seen.indexOf("Conversation")), "Answer Triage");
});

test("Work started by hand reads from its task to its report", async () => {
  const html = await page("byhand", "/work?id=w-hand");
  has(
    text(html),
    "priya asked for this",
    "Find the feature flags that no code reads any more",
    "4 of the 37 flags are never read",
    "Nothing more. Finished 47h ago.",
  );
  // Nothing but its scope says where it came from.
  has(html.replaceAll("<!-- -->", ""), "Shop</a>, from priya");
  // It has ended, so nothing reads a message.
  assert.ok(!html.includes('action="/work/message"'));
});

test("every state says what is happening and what to do", async () => {
  has(
    text(await page("running")),
    // What it is doing is one click from here.
    "What happens next An agent is working on it now Started 8m ago. View activity",
    "The agent reads it when this run ends.",
  );
  has(
    text(await page("failed")),
    "Retries used up after 3 failures",
    "Run again",
  );
  has(text(await page("held")), "Not before the sale ends", "Release");
  const limited = await page("limited");
  has(
    text(limited),
    `Held: Claude Code is at its usage limit until ${clock(Date.parse("2026-10-28T15:11:00Z"), Date.parse("2026-10-28T12:00:00Z"))}. It carries on by itself then.`,
    "It signs in with claude-plan.",
    "Carry on with api",
    "Carry on with codex",
    "Release hold",
    "without the conversation so far",
    "Stopped at the account's usage limit.",
  );
  has(limited, "action=carry-on", "binding=api");
  assert.ok(!text(limited).includes("No run starts until it is released"));
  const outage = text(await page("outage"));
  has(
    outage,
    `Held: Waiting for Anthropic to answer. Next try at ${clock(Date.parse("2026-10-28T12:09:00Z"), Date.parse("2026-10-28T12:00:00Z"))}.`,
    "It signs in with claude-plan.",
    "Release hold",
    "Stopped: a service it needs didn't answer.",
  );
  assert.ok(!outage.includes("No run starts until it is released"));
  const idle = text(await page("idle"));
  has(
    idle,
    "Nothing is left to do",
    "It runs again when something new comes in from Slack.",
    "Idle Work has no wait to wake",
  );
  assert.ok(!/Waiting/.test(idle), idle);
  has(text(await page("finished")), "Merged in #203.", "Finished 3d ago");
  const asking = await page("asking");
  has(text(asking), "It needs an answer from you", "Which way?", "Send");
  // The answer goes in the question's form, not beside it.
  assert.ok(!asking.includes('action="/work/message"'));
  has(text(await page("missing")), "No such Work");
});

test("erased Work says who had its words erased, and when", async () => {
  const story = text(await page("erased", "/work?id=w-done"));
  has(story, "Erased by alice on 2026-10-28", "acme/shop#201", "Finished 3d");
  for (const gone of ["VAT number", "Merged in #203", "Priya"])
    assert.ok(!story.includes(gone), `still says ${gone}:\n${story}`);
  const events = text(await page("erased", "/work?id=w-done&tab=events"));
  has(events, "Content Erased by alice on 2026-10-28");
});

test("Work held for capacity says that it starts by itself, and when", async () => {
  const now = Date.parse("2026-10-28T12:00:00Z");
  const next = `It's tried again at ${clock(Date.parse("2026-10-28T12:09:00Z"), now)}.`;
  const starts = "It starts by itself when there is room.";
  const ends = `Room is expected from ${clock(Date.parse("2026-11-01T00:00:00Z"), now)}.`;
  for (const [name, title, ...wants] of [
    ["capacity", `container capacity. ${next}`, "All 4 runners are in use."],
    [
      "capacityquota",
      `container capacity. ${next}`,
      "The plan's 300 runner-minutes for this month are used up.",
      ends,
    ],
    ["capacityexecutor", `executor capacity. ${next}`],
    // One an earlier version placed knows neither what refused it nor when it
    // is next tried.
    ["capacityold", "capacity."],
  ] as const) {
    const html = await page(name);
    const seen = text(html);
    has(seen, `Held: waiting for ${title}`, starts, ...wants);
    if (name === "capacityold") assert.ok(!seen.includes("tried again"), seen);
    if (name !== "capacityquota") assert.ok(!seen.includes("expected"), seen);
    assert.ok(!seen.includes("No run starts until it is released"), seen);
    assert.ok(!/\d{4}-\d\d-\d\dT/.test(seen), seen);
    releases(html, false);
  }
});

/** Whether the page offers Release hold, and as its main button. */
function releases(html: string, main: boolean) {
  const button = /<a class="([^"]*)"[^>]*>Release hold<\/a>/g;
  const classes = [...html.matchAll(button)].map((m) => m[1]!);
  assert.ok(classes.length > 0, `no Release hold:\n${html}`);
  assert.equal(
    classes.some((c) => c.includes("btn-primary")),
    main,
    classes.join(", "),
  );
}

test("every other hold says who or what ends it", async () => {
  const stays = "No run starts until it is released. Events keep queueing.";
  const secret = await page("nosecret");
  has(
    text(secret),
    "Held: Waiting for the secret openrouter to be stored.",
    "It starts by itself once it is stored. Events keep queueing.",
  );
  has(secret, "<code>openrouter</code>");
  assert.ok(!text(secret).includes(stays));
  releases(secret, false);
  // A release lets this one in for good, so it is still the main button.
  const admission = await page("admission");
  has(
    text(admission),
    "Held 26h ago",
    "Waiting for a place",
    "It starts by itself when a place opens. Events keep queueing.",
  );
  assert.ok(!text(admission).includes(stays));
  releases(admission, true);
  for (const [name, reason] of [
    ["held", "Not before the sale ends"],
    ["budget", "Over budget: 40 of 40 turns used today."],
  ] as const) {
    const html = await page(name);
    has(text(html), "Held 26h ago", reason, stays);
    assert.ok(!text(html).includes("by itself"), text(html));
    releases(html, true);
  }
  for (const name of ["limited", "outage"]) releases(await page(name), false);
});

test("a turn that asked something of a person says who has to act", async () => {
  const html = await page("help", "/work?id=w-help");
  const seen = text(html);
  has(
    seen,
    "Needs you",
    "The agent asked for an answer and is waiting for it",
    "You can also reply in a message below.",
    "Finish without an answer",
  );
  has(html, 'href="https://example.com/thread/3.4"', "action=cancel-work");
  // The question is what happens next, not also what came of it.
  const next = seen.slice(
    seen.indexOf("What happens next"),
    seen.indexOf("Conversation"),
  );
  has(next, "import.log ? I can");
  const came = seen.slice(
    seen.indexOf("What came of it"),
    seen.indexOf("What happens next"),
  );
  assert.ok(!came.includes("Can you send me"), came);
  assert.ok(!seen.includes("Nothing is left to do"));

  const review = await page("review", "/work?id=w-review");
  has(
    text(review),
    "The agent asked for a review and is waiting for it",
    "Finish without a review",
  );
  has(review, 'href="https://example.com/pull/226"');
  assert.ok(!text(review).includes("Nothing is left to do"));

  const needs = await page("needs", "/attention");
  has(
    text(needs),
    "Needs an answer",
    "asked for the log.",
    "Needs a review",
    "Finish without an answer",
  );
  has(needs, 'href="/work?id=w-help"', 'href="/work?id=w-review"');
});

test("a launch under way says what it is doing and shows its steps", async () => {
  const html = await page("launching");
  has(
    text(html),
    "What happens next An agent is starting: cloning the repository Started 1m ago.",
    "Issue assigned. The agent is starting: cloning the repository.",
    "workspace",
    "running",
  );
  has(html, '<details class="launch" open=""');
  assert.ok(!text(html).includes("working on it now"));
  assert.ok(!text(html).includes("The agent has been working"));
  assert.ok(!text(html).includes("View activity"));
});

test("a run no runner was free for says so, and is never what came of it", async () => {
  const html = text(await page("refused"));
  has(
    html,
    "What came of it Nothing yet.",
    "An agent is working on it now",
    "Issue assigned. No runner was free, so it waited for one. View activity It was tried again 56 seconds later.",
    "No runner was free, so it waited for one. View activity It was tried again 3 minutes later.",
    "The agent has been working for 5m.",
  );
  assert.ok(!html.includes("Cancelled"));
  assert.ok(!html.includes("The agent ran for"));
  // Trying again is no new reason to run.
  assert.equal(html.split("Issue assigned").length, 2);
});

test("an awaited action no panel shows is still offered", async () => {
  has(await page("asking"), "Approve the plan", 'value="approve"');
  // Not under the other question's words.
  const seen = text(await page("asking"));
  assert.equal(seen.split("Remove the old checkout now").length, 2);
});

test("a new question never keeps the last one's answer", () => {
  const ask = (text: string, awaited = true): Panel => ({
    provider: "acme/gate",
    id: "p",
    title: "Approve?",
    sections: [
      {
        text,
        actions: [{ provider: "acme/gate", id: "a", label: "Answer", awaited }],
      },
    ],
  });
  assert.equal(panelKey(ask("one"), "1.1"), panelKey(ask("one"), "1.1"));
  assert.notEqual(panelKey(ask("one"), "1.1"), panelKey(ask("two"), "1.1"));
  assert.notEqual(panelKey(ask("one"), "1.1"), panelKey(ask("one"), "1.2"));
  // A panel that isn't asking keeps what is being typed as its text changes.
  assert.equal(
    panelKey(ask("one", false), "1.1"),
    panelKey(ask("two", false), "1.2"),
  );
});

test("times and counts", () => {
  assert.deepEqual(
    [45_000, 6 * 6e4, 91 * 6e4, 600 * 6e4, 12 * 864e5].map(long),
    ["45s", "6m", "1h 31m", "10h", "12d"],
  );
  assert.deepEqual([60_000, 11 * 864e5].map(spell), ["1m", "11 days"]);
  assert.equal(ago(1000, 2000), "just now");
  assert.deepEqual(
    [share(0, 9), share(1, 9999), share(1, 9)],
    ["0%", "<1%", "11%"],
  );
  assert.deepEqual(
    [count(1, "run"), count(1200, "run")],
    ["1 run", "1,200 runs"],
  );
  assert.deepEqual(
    [tally(0, 1), tally(0, 1200), tally(1, 2), tally(3, 0)],
    [
      "1 has finished.",
      "1,200 have finished.",
      "1 is open and 2 have finished.",
      "3 are open.",
    ],
  );
  assert.deepEqual([undefined, "open", "finished", "all"].map(unreadWork), [
    "",
    "Open Work could not be read",
    "Finished Work could not be read",
    "Work could not be read",
  ]);
  assert.deepEqual(
    ["open", "needs you", "finished"].flatMap((s) => [
      missed(1, s),
      missed(2, s),
    ]),
    [
      "it isn't open",
      "none are open",
      "it doesn't need you",
      "none need you",
      "it hasn't finished",
      "none have finished",
    ],
  );
});

test("a proxy's gateway error reads as the view not answering yet", () => {
  for (const status of [502, 503, 504])
    assert.match(unanswered(status), /may be restarting\. Trying again\.$/);
  assert.match(unanswered(401), /Sign in again/);
  assert.match(unanswered(500), /could not refresh \(500\)/);
});

test("a Work's flow says what led to what, and how each part stands", async () => {
  let html = await page("flow", "/work?id=w-flow&tab=flow");
  has(
    text(html),
    "Conversation Flow Events",
    "app #10 This Work Add usage reports Asked for by Priya Finished in 12m",
    "app #11 Approve the wording For a person Closed after 4h 40m Follows from app #10.",
    "Carried on after #11 was closed and Priya commented on the issue Finished in 5m",
    "site PR #21 The new wording Approved and merged after 15m Follows from site #20.",
  );
  // A box opens its Work, or the item when no Work is on it, and never the
  // page it is on.
  has(
    html,
    'href="/work?id=w-review-21"',
    '<a href="https://example.com/app/issues/11">Approve the wording</a>',
  );
  assert.ok(!html.includes('href="/work?id=w-flow"'));
  assert.equal(html.match(/role="listitem"/g)?.length, 8);
  // Only the boxes are read out, not the lines.
  assert.equal(
    html.match(/<svg class="led-lines/g)?.length,
    html.match(/<svg class="led-lines[^>]*aria-hidden="true"/g)?.length,
  );

  html = await page("flowpart", "/work?id=w-flow&tab=flow");
  has(
    text(html),
    "Publish the wording Open, 1h 5m so far",
    "The new wording Running, 12m so far",
    "Waiting for #20 in site to close, 1h 4m so far",
  );
});

test("a flow keeps the place of what the reader can't see", async () => {
  const html = text(await page("flowhidden", "/work?id=w-flow&tab=flow"));
  has(
    html,
    "Work in a project you can't open Finished",
    "Erased Work Finished in 18m",
    "At least 3 more things came of this than are shown here.",
  );
  for (const word of ["site", "#20", "#21", "Publish", "Build it"])
    assert.ok(!html.includes(word), `says ${word}`);
});

test("Work that is all of its flow has no Flow tab", async () => {
  const html = await page("waiting", "/work?id=w-wait&tab=flow");
  assert.ok(!text(html).includes("Flow"));
  has(html, 'class="tab is-on" aria-pressed="true">Conversation');
});

test("a line beside a row of a flow is as tall as that row", async () => {
  const view = JSON.parse(
    await readFile(new URL("data/flow.json", import.meta.url), "utf8"),
  ) as View;
  view.work!.flow!.links.push({ from: "a", to: "e", kind: "opened" });
  globalThis.location = new URL(
    "http://127.0.0.1/work?id=w-flow&tab=flow",
  ) as unknown as Location;
  const rows = [...draw(view).matchAll(/led-lane"[^>]*grid-row:([^";]*)/g)];
  assert.deepEqual(
    rows.map((m) => m[1]),
    ["3 / 4", "5 / 6"],
  );
});
