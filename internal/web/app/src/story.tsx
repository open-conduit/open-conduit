// A Work as a conversation: what was asked, what came of it, and what people
// and the agent said and did between, oldest first (story.go).
import { useState, type ReactNode } from "react";
import { ActivityLog, Launches } from "./activity.tsx";
import {
  actionKey,
  ActionForm,
  FailureMore,
  FormFields,
  Inline,
  Out,
  takesText,
} from "./parts.tsx";
import type { Detail, Link, StoryItem, Stretch, Turn } from "./types.ts";
import { clock, count, long, startingOn } from "./words.ts";
import { keyOf, LATEST } from "./work.tsx";

/** What someone wrote. The server escaped it (prose). */
function Prose({ html }: { html: string }) {
  return <div className="wrote" dangerouslySetInnerHTML={{ __html: html }} />;
}

/** What someone wrote, cut short when it is long. */
export function Clamped({ html }: { html: string }) {
  const [all, setAll] = useState(false);
  if (html.length < 900) return <Prose html={html} />;
  return (
    <div>
      <div className={all ? undefined : "clamp"}>
        <Prose html={html} />
      </div>
      <button
        type="button"
        className="link-btn"
        aria-expanded={all}
        onClick={() => setAll(!all)}
      >
        {all ? "Show less" : "Show all"}
      </button>
    </div>
  );
}

export function Links({ links }: { links?: Link[] }) {
  if (!links?.length) return null;
  return (
    <p className="made">
      {links.map((l) => (
        <Out key={l.url} href={l.url}>
          {l.label}
        </Out>
      ))}
    </p>
  );
}

/** One of the three questions a Work's page answers first. */
export function Part({
  title,
  children,
}: {
  title: string;
  children: ReactNode;
}) {
  return (
    <section className="part">
      <h2>{title}</h2>
      <div className="now">{children}</div>
    </section>
  );
}

export function Asked({ work, now }: { work: Detail; now: number }) {
  const r = work.request;
  return (
    <Part title="What was asked">
      {(r.who || r.at) && (
        <p className="by">
          {r.who && <b>{r.who}</b>} {r.body && r.text}{" "}
          {r.at ? <time>{clock(r.at, now)}</time> : null}
        </p>
      )}
      {r.body ? (
        <Clamped html={r.body} />
      ) : (
        <p className="said">
          <Inline text={r.text ?? ""} />
        </p>
      )}
      {!!r.more && (
        <p className="muted">
          {count(r.more, "more message")} from people since, below.
        </p>
      )}
    </Part>
  );
}

export function Came({ work, now }: { work: Detail; now: number }) {
  const c = work.came;
  const nothing = !c.body && !c.since;
  return (
    <Part title="What came of it">
      {c.body && !!c.at && (
        <p className="by">
          {c.text && (
            <>
              <b>The agent</b> {c.text}{" "}
            </>
          )}
          <time>{clock(c.at, now)}</time>
        </p>
      )}
      {c.summary && (
        <p className="said">
          <Inline text={c.summary} />
        </p>
      )}
      {c.body && <Clamped html={c.body} />}
      {c.since && (
        <p className="said">
          {c.failed ? "The last run failed: " : c.body ? "Since then: " : ""}
          <Inline text={c.since} />
        </p>
      )}
      {nothing && (
        <p className="muted">
          {c.failed ? "Nothing yet: the last run failed." : "Nothing yet."}
        </p>
      )}
      <Links links={c.links} />
    </Part>
  );
}

interface StoryProps {
  work: Detail;
  now: number;
  open: string;
  onOpen: (key: string) => void;
  all: boolean;
  onAll: () => void;
}

/** Everything said and done, oldest first, with the waits between. */
export function Story({ work, now, open, onOpen, all, onAll }: StoryProps) {
  const from = all ? 0 : Math.max(0, work.story.length - LATEST);
  const shown = work.story.slice(from);
  return (
    <>
      {from > 0 && (
        <div className="sheet-head-more">
          <button type="button" className="link-btn" onClick={onAll}>
            Show {from} earlier
          </button>
        </div>
      )}
      {from === 0 && !!work.dropped && (
        <p className="sheet-head-more quiet">
          {count(work.dropped, "earlier turn")} no longer kept.
        </p>
      )}
      <ol className="story" data-rows="">
        {shown.length === 0 && (
          <li className="acts-note">
            {work.hold ? "Held before its first run." : "Nothing has run yet."}
          </li>
        )}
        {shown.map((it) => {
          if (it.kind !== "run")
            return (
              <Said key={`${it.kind} ${it.event ?? it.at}`} it={it} now={now} />
            );
          const i = work.runs.findIndex((r) => keyOf(r) === keyOf(it));
          const s = work.runs[i];
          return (
            s && (
              <Run
                key={keyOf(it)}
                s={s}
                why={it.text}
                turn={work.turns.find((t) => t.n === s.turn)}
                latest={work.runs[i + 1]?.turn !== s.turn}
                now={now}
                open={open === keyOf(it)}
                onOpen={() => onOpen(open === keyOf(it) ? "" : keyOf(it))}
              />
            )
          );
        })}
      </ol>
    </>
  );
}

function When({ at, now }: { at: number; now: number }) {
  return <time title={new Date(at).toLocaleString()}>{clock(at, now)}</time>;
}

function Said({ it, now }: { it: StoryItem; now: number }) {
  if (it.kind === "wait")
    return (
      <li className="nap">
        <span>{it.text}</span>
      </li>
    );
  const who =
    it.who ||
    { work: "The agent", person: "Someone", other: "Another agent" }[
      it.speaker ?? "other"
    ];
  return (
    <li className={`entry is-${it.kind} by-${it.speaker ?? "none"}`}>
      <When at={it.at} now={now} />
      <div>
        <p className="by" title={it.type}>
          {it.kind === "said" && <b>{who}</b>} {it.text}
        </p>
        {it.body && <Clamped html={it.body} />}
        <Links links={it.links} />
      </div>
    </li>
  );
}

interface RunProps {
  s: Stretch;
  /** What started it, when nothing above says. */
  why: string;
  turn?: Turn;
  latest: boolean;
  now: number;
  open: boolean;
  onOpen: () => void;
}

function Run({ s, why, turn, latest, now, open, onOpen }: RunProps) {
  const failed = s.tone === "fail";
  const live = !s.b;
  const starting = live && turn?.starting;
  const ran = long((s.b || now) - s.a);
  return (
    <li
      className={`entry is-run is-${s.tone}${live ? " is-live" : ""}`}
      id={`run-${keyOf(s)}`}
      tabIndex={-1}
      data-row=""
      data-error={failed ? "" : undefined}
    >
      <When at={s.a} now={now} />
      <div>
        <p className="by" title={s.type}>
          {why && `${why}. `}
          {starting
            ? `The agent is ${startingOn(turn)}.`
            : live
              ? `The agent has been working for ${ran}.`
              : s.refused
                ? s.summary
                : failed
                  ? `The agent ran for ${ran} and failed.`
                  : `The agent ran for ${ran}.`}{" "}
          {turn && !starting && (
            <button
              type="button"
              className="link-btn"
              aria-expanded={open}
              onClick={onOpen}
              data-open=""
            >
              {open ? "Hide activity" : "View activity"}
            </button>
          )}
        </p>
        {s.summary && !s.refused && (
          <p>
            <Inline text={s.summary} />
          </p>
        )}
        {failed && <FailureMore failure={s.failure} />}
        {s.followed && <p>{s.followed}</p>}
        {s.report && (
          <details className="report">
            <summary className="link-btn">Report</summary>
            <Prose html={s.report} />
          </details>
        )}
        {s.result && (
          <details className="report">
            <summary className="link-btn">Answer</summary>
            <Prose html={s.result} />
          </details>
        )}
        {turn && latest && (open || starting) && <Launches turn={turn} />}
        {open && turn && (
          <ActivityLog
            turn={turn}
            segment={s.segment}
            latest={latest}
            now={now}
          />
        )}
      </div>
    </li>
  );
}

/** A box to write to the Work: its extension's own, else the host's. */
export function MessageBox({ work }: { work: Detail }) {
  const own = work.extra.filter(takesText);
  if (own.length > 0)
    return (
      <div className="sheet-foot tell">
        {own.map((a) => (
          <ActionForm
            key={actionKey(a, work.asked)}
            action={a}
            work={work.id}
          />
        ))}
      </div>
    );
  if (!work.message) return null;
  return (
    <form method="post" action="/work/message" className="sheet-foot tell">
      <FormFields values={{ work: work.id }} />
      <label className="field">
        <span>Send a message</span>
        <textarea
          name="text"
          rows={2}
          required
          aria-describedby="tell-note"
          placeholder="Ask for a change, or add something it should know"
        />
      </label>
      <div className="tell-foot">
        <span className="quiet" id="tell-note">
          {work.message.note}
        </span>
        <button className="btn btn-primary">Send</button>
      </div>
    </form>
  );
}
