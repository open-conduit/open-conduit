// static/theme.js: where the light or dark choice is kept, and which one
// the page opens with. It runs as the page runs it, against a stand-in for
// the browser's cookies that takes one only for a domain the page is on.

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { runInNewContext } from "node:vm";

const script = readFileSync(
  new URL("../../static/theme.js", import.meta.url),
  "utf8",
);

class Browser {
  storage = new Map<string, string>();
  cookies = new Map<string, string>();
  written: string[] = [];

  // open loads a page and returns its theme and its theme menu.
  open(domain?: string, url = "https://view.acme.example/") {
    const { protocol, hostname } = new URL(url);
    const { storage, cookies, written } = this;
    const dataset: Record<string, string> = domain
      ? { themeDomain: domain }
      : {};
    let chosen: (e: { detail: string }) => void = () => {};
    runInNewContext(script, {
      location: { protocol },
      localStorage: {
        getItem: (k: string) => storage.get(k) ?? null,
        setItem: (k: string, v: string) => storage.set(k, v),
        removeItem: (k: string) => storage.delete(k),
      },
      document: {
        documentElement: { dataset },
        addEventListener: (name: string, f: typeof chosen) => {
          if (name === "oc:theme") chosen = f;
        },
        get cookie() {
          return [...cookies].map(([k, v]) => `${k}=${v}`).join("; ");
        },
        set cookie(c: string) {
          written.push(c);
          const on = /; Domain=([^;]+)/.exec(c)?.[1];
          if (on && !`.${hostname}`.endsWith(`.${on}`)) return;
          const [, k = "", v = ""] = /^([^=]*)=([^;]*)/.exec(c) ?? [];
          if (c.includes("; Max-Age=0;")) cookies.delete(k);
          else cookies.set(k, v);
        },
      },
    });
    return {
      get theme() {
        return dataset.theme;
      },
      choose: (t: string) => chosen({ detail: t }),
    };
  }
}

test("without a domain the choice stays in this origin's storage", () => {
  const b = new Browser();
  assert.equal(b.open().theme, undefined);
  b.open().choose("dark");
  assert.equal(b.open().theme, "dark");
  b.cookies.set("oc-theme", "light"); // another site's: not asked for
  assert.equal(b.open().theme, "dark");
  assert.deepEqual(b.written, []);
});

test("with a domain the choice is the shared cookie's, both ways", () => {
  const b = new Browser();
  assert.equal(b.open("acme.example").theme, undefined);
  b.cookies.set("other", "1");
  b.cookies.set("oc-theme", "light"); // the host's site
  const page = b.open("acme.example");
  assert.equal(page.theme, "light");
  page.choose("dark");
  assert.equal(b.cookies.get("oc-theme"), "dark");
  assert.match(
    b.written.at(-1)!,
    /^oc-theme=dark; Domain=acme\.example; Path=\/; Max-Age=\d+; SameSite=Lax; Secure$/,
  );
  assert.equal(b.storage.size, 0);
  assert.equal(b.open("acme.example").theme, "dark");
});

test("the cookie is Secure only on HTTPS", () => {
  const b = new Browser();
  b.open("acme.example", "http://view.acme.example/").choose("dark");
  assert.doesNotMatch(b.written.at(-1)!, /Secure/);
});

test("an earlier choice moves to the cookie once", () => {
  const b = new Browser();
  b.storage.set("oc-theme", "dark");
  assert.equal(b.open("acme.example").theme, "dark");
  assert.equal(b.cookies.get("oc-theme"), "dark");
  assert.equal(b.storage.size, 0);
  b.cookies.clear(); // the host's site went back to the system's
  assert.equal(b.open("acme.example").theme, undefined);
});

test("the cookie wins over an earlier choice, which is dropped", () => {
  const b = new Browser();
  b.storage.set("oc-theme", "dark");
  b.cookies.set("oc-theme", "light");
  assert.equal(b.open("acme.example").theme, "light");
  assert.equal(b.storage.size, 0);
  assert.deepEqual(b.written, []); // the host's cookie is left as it set it
});

test("any value but light and dark is no choice", () => {
  const b = new Browser();
  b.cookies.set("oc-theme", "neon");
  assert.equal(b.open("acme.example").theme, undefined);
});

test("a page off the domain still remembers its choice", () => {
  const b = new Browser();
  const url = "http://127.0.0.1:7420/";
  b.open("acme.example", url).choose("dark");
  assert.equal(b.cookies.size, 0);
  assert.equal(b.open("acme.example", url).theme, "dark");
});

test("choosing the system's forgets the choice made here", () => {
  const b = new Browser();
  const page = b.open();
  page.choose("dark");
  assert.equal(page.theme, "dark");
  page.choose("system");
  assert.equal(page.theme, undefined);
  assert.equal(b.storage.size, 0);
  assert.equal(b.open().theme, undefined);
  assert.deepEqual(b.written, []);
});

test("choosing the system's clears the shared cookie", () => {
  const b = new Browser();
  b.cookies.set("other", "1");
  b.cookies.set("oc-theme", "light"); // the host's site
  const page = b.open("acme.example");
  page.choose("system");
  assert.equal(page.theme, undefined);
  assert.deepEqual([...b.cookies.keys()], ["other"]);
  assert.match(b.written.at(-1)!, /; Domain=acme\.example; Path=\/;/);
  assert.equal(b.open("acme.example").theme, undefined);
});

test("a page off the domain can go back to the system's", () => {
  const b = new Browser();
  const url = "http://127.0.0.1:7420/";
  const page = b.open("acme.example", url);
  page.choose("dark");
  page.choose("system");
  assert.equal(b.open("acme.example", url).theme, undefined);
});
