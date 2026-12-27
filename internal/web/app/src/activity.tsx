// What an agent did in one run, opened in place.
import { useCallback, useEffect, useRef, useState } from "react";
import { usePage } from "./page.ts";
import type { Activity, Turn } from "./types.ts";
import { clock, count, long } from "./words.ts";

declare global {
  interface Window {
    /** Replaces a region's HTML, keeping open what a person opened (app.js). */
    ocRedraw(root: Element, html: string): void;
  }
}

/** How often a running agent's activity is read. */
const LIVE = 2_000;

interface Props {
  turn: Turn;
  segment: number;
  /** Whether this is the turn's latest run, whose raw output the view links. */
  latest: boolean;
  now: number;
}

export function ActivityLog({ turn, segment, latest, now }: Props) {
  const { refresh, view } = usePage();
  const [data, setData] = useState<Activity | null>(null);
  const [error, setError] = useState("");
  const [off, setOff] = useState<ReadonlySet<string>>(new Set());
  const [query, setQuery] = useState("");
  const [expanded, setExpanded] = useState(false);
  const log = useRef<HTMLDivElement>(null);

  // A run's latest segment is asked for as such, so it is read live.
  const url = `/run/activity?${new URLSearchParams({ run: turn.id, ...(latest ? {} : { segment: String(segment) }) })}`;
  const live = data?.live ?? true;
  useEffect(() => {
    let gone = false;
    let timer: ReturnType<typeof setTimeout>;
    let wasLive = false;
    let first = true;
    const read = async () => {
      let again = wasLive;
      if (first || !document.hidden) {
        first = false;
        try {
          const res = await fetch(url, { credentials: "same-origin" });
          if (!res.ok) throw new Error((await res.text()).trim());
          const next = (await res.json()) as Activity;
          if (gone) return;
          setData(next);
          setError("");
          if (wasLive && !next.live) refresh();
          again = wasLive = next.live;
        } catch (e) {
          if (gone) return;
          setError(e instanceof Error ? e.message : String(e));
        }
      }
      if (again && !gone) timer = setTimeout(() => void read(), LIVE);
    };
    void read();
    return () => {
      gone = true;
      clearTimeout(timer);
    };
  }, [url, refresh]);

  // The log is the server's escaped HTML (conversation.html). The filters
  // hide its rows, which carry their kind.
  const filter = useCallback(() => {
    const words = query.trim().toLowerCase();
    log.current?.querySelectorAll<HTMLElement>("[data-f]").forEach((el) => {
      el.hidden =
        off.has(el.dataset.f ?? "") ||
        (words !== "" && !(el.textContent ?? "").toLowerCase().includes(words));
    });
  }, [off, query]);
  const html = data?.html;
  useEffect(() => {
    const el = log.current;
    if (!el || html === undefined) return;
    // Follow a running agent while the end is in sight.
    const atEnd = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
    const first = el.childElementCount === 0;
    window.ocRedraw(el, html);
    if (live && (atEnd || first)) el.scrollTop = el.scrollHeight;
    // Its end is what the agent is doing now, so opening it shows that.
    if (live && first) el.scrollIntoView({ block: "nearest" });
  }, [html, live]);
  useEffect(filter, [filter, html]);

  const failure = () => {
    const el = log.current?.querySelector("#first-error, .is-error");
    const row = el?.closest("details") ?? el?.nextElementSibling;
    if (row instanceof HTMLDetailsElement) row.open = true;
    (row ?? el)?.scrollIntoView({ block: "center" });
    row?.querySelector("summary")?.focus({ preventScroll: true });
  };

  if (!data)
    return (
      <p className="acts-note">
        {error ? `Activity could not be read: ${error}` : "Loading"}
      </p>
    );
  const facts = [
    turn.executor || turn.binding,
    data.model,
    data.calls > 0 && count(data.calls, "model call"),
    data.tools > 0 && count(data.tools, "tool call"),
    turn.cost,
    turn.tokens,
    turn.workspace,
    turn.deadline ? `stops ${clock(turn.deadline, now)}` : "",
  ].filter(Boolean);
  return (
    <div className="activity">
      <p className="acts-facts">{facts.join(", ")}</p>
      {data.filters.length > 0 && (
        <div className="acts-tools" role="group" aria-label="Activity">
          {data.filters.map((f) => (
            <button
              key={f.id}
              type="button"
              className={`tab${off.has(f.id) ? "" : " is-on"}`}
              aria-pressed={!off.has(f.id)}
              onClick={() =>
                setOff((was) => {
                  const next = new Set(was);
                  if (!next.delete(f.id)) next.add(f.id);
                  return next;
                })
              }
            >
              {f.label} <span>{f.n}</span>
            </button>
          ))}
          <span className="gap" />
          {data.errors > 0 && (
            <button
              type="button"
              className="btn btn-sm btn-fail"
              onClick={failure}
            >
              First failure
            </button>
          )}
          <button
            type="button"
            className="btn btn-sm"
            onClick={() => {
              log.current
                ?.querySelectorAll("details")
                .forEach((d) => (d.open = !expanded));
              setExpanded(!expanded);
            }}
          >
            {expanded ? "Collapse all" : "Expand all"}
          </button>
          <input
            type="search"
            className="find"
            placeholder="Find"
            aria-label="Find in this activity"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
          />
        </div>
      )}
      {error && (
        <p className="acts-note">Activity could not be read: {error}</p>
      )}
      <div className="acts" ref={log} />
      {latest && (
        <p className="acts-raw">
          <a
            href={`/output?run=${encodeURIComponent(turn.id)}&pick=transcript`}
          >
            Transcript
          </a>
          <a href={`/output?run=${encodeURIComponent(turn.id)}&pick=log`}>
            Log
          </a>
          {!view.no_shell && (
            <button
              type="button"
              className="link-btn"
              data-copy={`open-conduit runs log ${turn.id} --transcript`}
            >
              Copy CLI command
            </button>
          )}
        </p>
      )}
    </div>
  );
}

/** The steps of each launch a run made, open while one is under way. */
export function Launches({ turn }: { turn: Turn }) {
  return (
    <>
      {turn.launches?.map((l, i) => (
        <details
          key={i}
          className="launch"
          open={(turn.starting && !turn.launches?.[i + 1]) || undefined}
        >
          <summary className="link-btn">
            {l.label}: {long(l.took)}
          </summary>
          <table>
            <thead>
              <tr>
                <th>Phase</th>
                <th>Took</th>
                <th>Outcome</th>
              </tr>
            </thead>
            <tbody>
              {l.phases.map((p, k) => (
                <tr key={k}>
                  <td className={p.inside ? "is-inside" : undefined}>
                    {p.name}
                  </td>
                  <td>{long(p.took)}</td>
                  <td className={p.outcome ? "fail-text" : undefined}>
                    {p.running ? "running" : p.outcome || "ok"}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </details>
      ))}
    </>
  );
}
