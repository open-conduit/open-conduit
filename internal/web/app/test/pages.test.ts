// Draws each page from the data the Go server sends for it (test/data, which
// viewdata_test.go writes).
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";
import { build } from "esbuild";
import type { Panel, View } from "../src/types.ts";
import { ago, count, long, share } from "../src/words.ts";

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
  has(text(await page("nomatch", "/?q=nothing")), "Nothing matches");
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

test("a Work's page reads as what woke it and what it waits for", async () => {
  const seen = text(await page("waiting", "/work?id=w-wait"));
  has(
    seen,
    "Agent time 1h 29m",
    "Runs 3",
    "Wakes on Review submitted Checks failed Pull request merged",
    "Then waited for review of PR #221",
  );
  // Latest first.
  assert.ok(seen.indexOf("Waited 7h 40m") < seen.indexOf("Issue assigned"));
  has(
    text(await page("waiting", "/work?id=w-wait&tab=events")),
    "github.checks.failed",
    "mentions : not a comment",
  );
});

test("every state says what is happening and what to do", async () => {
  has(text(await page("running")), "Running", "Started 8m ago");
  has(
    text(await page("failed")),
    "Retries used up after 3 failures",
    "Run again",
  );
  has(text(await page("held")), "Not before the sale ends", "Release");
  const idle = text(await page("idle"));
  has(
    idle,
    "Finished its turn",
    "Answered in the thread",
    "The next Slack event for it starts a run.",
    "Idle Work has no wait to wake",
  );
  assert.ok(!/Waiting|No wait condition/.test(idle), idle);
  has(text(await page("finished")), "Finished 3d ago", "Merged in #203.");
  has(text(await page("asking")), "Which way?", "Send");
  has(text(await page("missing")), "No such Work");
});

test("a launch under way shows its steps", async () => {
  has(text(await page("launching")), "Starting.", "workspace", "running");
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
  assert.equal(ago(1000, 2000), "just now");
  assert.deepEqual(
    [share(0, 9), share(1, 9999), share(1, 9)],
    ["0%", "<1%", "11%"],
  );
  assert.deepEqual(
    [count(1, "run"), count(1200, "run")],
    ["1 run", "1,200 runs"],
  );
});
