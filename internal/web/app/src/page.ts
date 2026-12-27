// The page's data: what the server put in it, and how it is read again.
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useRef,
  useState,
} from "react";
import type { Status, View } from "./types.ts";

/** How often a visible page reads its data again. */
const REFRESH = 10_000;

const SILENT =
  "Open Conduit isn't answering. It may be restarting. Trying again.";

/** Why a read whose answer isn't the page's data failed, by its status. */
export function unanswered(status: number): string {
  if (status === 401)
    return "Your session ended. Sign in again to refresh this page.";
  // A reverse proxy answers for a view that is down, as while it upgrades.
  if (status === 502 || status === 503 || status === 504) return SILENT;
  return `This page could not refresh (${status}).`;
}

export interface Page {
  view: View;
  /** Why the last read failed, while the page shows what it had. */
  stale: string;
  busy: boolean;
  /** Shows another URL of this page without loading it. */
  go(href: string, replace?: boolean): void;
  refresh(): void;
}

export const PageContext = createContext<Page | null>(null);
export function usePage(): Page {
  const p = useContext(PageContext);
  if (!p) throw new Error("no page");
  return p;
}

export function jsonURL(href: string): string {
  const u = new URL(href, location.origin);
  u.searchParams.set("format", "json");
  return u.pathname + u.search;
}

export function useView(first: View): Page {
  const [view, setView] = useState(first);
  const [stale, setStale] = useState("");
  const [busy, setBusy] = useState(false);
  const latest = useRef(0);
  const reading = useRef(false);

  const read = useCallback(async (shown: boolean) => {
    // A slow daemon's answer is waited for, not asked for again; a page the
    // person asked for is read whatever is under way.
    if (!shown && reading.current) return;
    const n = ++latest.current;
    reading.current = true;
    if (shown) setBusy(true);
    try {
      const res = await fetch(jsonURL(location.href), {
        credentials: "same-origin",
      });
      const isJSON = res.headers
        .get("Content-Type")
        ?.startsWith("application/json");
      if (n !== latest.current) return;
      if (!isJSON) {
        setStale(unanswered(res.status));
        return;
      }
      const next = (await res.json()) as View;
      if (n !== latest.current) return;
      if (!next.unread) {
        setView(next);
        setStale("");
        showCount(next.needs_you);
        if (next.status) showStatus(next.status);
      } else {
        setStale(next.error ?? "");
      }
    } catch {
      if (n === latest.current) setStale(SILENT);
    } finally {
      if (n === latest.current) {
        reading.current = false;
        setBusy(false);
      }
    }
  }, []);

  const go = useCallback(
    (href: string, replace = false) => {
      history[replace ? "replaceState" : "pushState"](null, "", href);
      void read(true);
    },
    [read],
  );
  const refresh = useCallback(() => void read(false), [read]);

  useEffect(() => {
    const back = () => void read(true);
    const tick = () => {
      if (!document.hidden) refresh();
    };
    const timer = setInterval(tick, REFRESH);
    window.addEventListener("popstate", back);
    document.addEventListener("visibilitychange", tick);
    return () => {
      clearInterval(timer);
      window.removeEventListener("popstate", back);
      document.removeEventListener("visibilitychange", tick);
    };
  }, [read, refresh]);

  return { view, stale, busy, go, refresh };
}

/** Keeps the status bar, which the server drew. */
function showStatus(s: Status): void {
  const item = (key: string) =>
    document.querySelector(`.status [data-status="${key}"]`);
  const set = (el: Element | null | undefined, text: string) => {
    if (el && el.textContent !== text) el.textContent = text;
  };
  const daemon = item("daemon");
  const dot = daemon?.querySelector(".st-dot");
  dot?.classList.toggle("is-up", s.ready);
  dot?.classList.toggle("is-wait", !s.ready);
  set(daemon?.lastElementChild, s.daemon);
  set(item("generation"), s.generation);
  for (const p of s.slots ?? []) {
    const used = item(`slots-${p.pool}`)?.querySelector("b");
    set(used, String(p.in_use));
    set(used?.nextElementSibling, p.rest);
  }
}

/** Keeps the count in the page's header and title, which the server drew. */
function showCount(n: number): void {
  const host = document.getElementById("host-bar");
  if (host && host.dataset.needsYou !== String(n))
    host.dataset.needsYou = String(n);
  const link = document.querySelector('.nav a[href="/attention"]');
  if (!link) return;
  let badge = link.querySelector(".nav-count");
  if (n && !badge) {
    badge = document.createElement("span");
    badge.className = "nav-count";
    link.append(badge);
  }
  if (n && badge) {
    badge.textContent = String(n);
    badge.setAttribute("aria-label", `${n} items`);
  } else {
    badge?.remove();
  }
  const bare = document.title.replace(/^\(\d+\) /, "");
  document.title = n ? `(${n}) ${bare}` : bare;
}
