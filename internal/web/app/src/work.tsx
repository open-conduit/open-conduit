// A Work's page: what it waits for, and what happened each time it woke.
import { useEffect, useState } from "react";
import { ActivityLog, Launches } from "./activity.tsx";
import { Events } from "./events.tsx";
import { RowText } from "./list.tsx";
import { usePage } from "./page.ts";
import {
  actionKey,
  ActionForm,
  Confirm,
  FailureMore,
  Head,
  Inline,
  Mark,
  Menu,
  Out,
  PanelBody,
  panelKey,
  Problems,
  Ribbon,
  Sheet,
  openFor,
} from "./parts.tsx";
import type { Detail, Stretch, Turn } from "./types.ts";
import { ago, clock, count, long, share } from "./words.ts";

// The server's label, but what a decision or repair asks is on the page and a
// completed Work's list is Finished.
const stateOf = (w: Detail) =>
  w.group === "attention"
    ? "Needs you"
    : w.state === "completed"
      ? "Finished"
      : w.label;
const keyOf = (s: Stretch) => `${s.turn}.${s.segment}`;

/** How many of the latest runs show before the earlier ones are asked for. */
const LATEST = 12;

export function WorkPage({ work }: { work: Detail }) {
  const { view } = usePage();
  const now = view.now;
  const asked = Number(new URLSearchParams(location.search).get("turn")) || 0;
  const [open, setOpen] = useState(() => {
    const s = work.runs.findLast((r) => r.turn === asked);
    return s ? keyOf(s) : "";
  });
  const [tab, setTab] = useState(() =>
    new URLSearchParams(location.search).get("tab") === "events"
      ? "events"
      : "",
  );
  const [all, setAll] = useState(false);
  const show = (t: string) => {
    setTab(t);
    const u = new URL(location.href);
    if (t) u.searchParams.set("tab", t);
    else u.searchParams.delete("tab");
    history.replaceState(null, "", u);
  };
  const jump = (turn: number, segment: number) => {
    const i = work.runs.findIndex(
      (r) => r.turn === turn && r.segment === segment,
    );
    const s = work.runs[i];
    if (!s) return;
    show("");
    if (i < work.runs.length - LATEST) setAll(true);
    requestAnimationFrame(() => {
      const el = document.getElementById(`run-${keyOf(s)}`);
      el?.scrollIntoView({ block: "center" });
      el?.focus({ preventScroll: true });
    });
  };
  // A link to one run opens it and shows it.
  useEffect(() => {
    const s = work.runs.findLast((r) => r.turn === asked);
    if (s) jump(s.turn, s.segment);
    // eslint-disable-next-line
  }, []);

  const life = work.life;
  const total = openFor(life, now);
  return (
    <div className="page">
      <Head
        crumb={
          <a className="crumb" href="/" data-back="">
            Work
          </a>
        }
        title={<Inline text={work.title} />}
        sub={
          <>
            <a href={`/?scope=${encodeURIComponent(work.scope)}`}>
              {work.scope_name}
            </a>{" "}
            {work.ref}
            {work.requester && `, from ${work.requester}`}
          </>
        }
      >
        <span className="state">
          <Mark kind={work.kind} />
          {stateOf(work)}
        </span>
        <Menu row={work} label="Actions" />
      </Head>
      <Problems />
      <Sheet className="lifetime">
        <div className="sheet-body">
          <dl className="figures">
            <Figure name="Open" value={long(total)} />
            <Figure name="Agent time" value={long(life.ran)} />
            <Figure name="Share" value={share(life.ran, total)} />
            <Figure
              name="Runs"
              value={String(work.runs.length + (work.dropped ?? 0))}
            />
          </dl>
          <Ribbon
            life={life}
            now={now}
            onPick={(s) => jump(s.turn, s.segment)}
          />
          <div className="life-ends">
            <span>{clock(life.start, now)}</span>
            <span>{life.end ? clock(life.end, now) : "now"}</span>
          </div>
        </div>
      </Sheet>
      <div className="cols">
        <div className="stack">
          <Now work={work} now={now} />
          <Sheet>
            <nav className="tabs2 in-sheet" aria-label="Show">
              <button
                type="button"
                className={`tab${tab ? "" : " is-on"}`}
                aria-pressed={!tab}
                onClick={() => show("")}
              >
                History
              </button>
              <button
                type="button"
                className={`tab${tab ? " is-on" : ""}`}
                aria-pressed={!!tab}
                onClick={() => show("events")}
              >
                Events <span>{work.events.length}</span>
              </button>
            </nav>
            {tab ? (
              <Events events={work.events} work={work.id} now={now} />
            ) : (
              <History
                work={work}
                now={now}
                open={open}
                onOpen={setOpen}
                all={all}
                onAll={() => setAll(true)}
              />
            )}
          </Sheet>
        </div>
        <Side work={work} now={now} />
      </div>
    </div>
  );
}

function Figure({ name, value }: { name: string; value: string }) {
  return (
    <div>
      <dt>{name}</dt>
      <dd>{value}</dd>
    </div>
  );
}

/** What the Work is doing or waiting for, and what a person can do about it. */
function Now({ work, now }: { work: Detail; now: number }) {
  const asks = work.extra.filter((a) => a.awaited);
  const last = work.runs.at(-1);
  const ended = last?.b ? `Last run ended ${ago(last.b, now)}.` : "";
  let title = "";
  let body: React.ReactNode = null;
  if (work.repair) {
    const r = work.repair;
    title = r.label;
    body = (
      <>
        <p className="said">
          <Inline text={r.text} />
        </p>
        <FailureMore failure={r.failure} />
        {r.policy && <p className="muted">{r.policy}</p>}
        <div className="row-gap">
          {work.primary && (
            <Confirm item={work.primary} className="btn btn-primary" />
          )}
          <Confirm item={{ label: "Hold", href: r.hold }} />
        </div>
      </>
    );
  } else if (work.hold) {
    title = `Held ${ago(work.hold.at, now)}`;
    body = (
      <>
        {work.hold.reason && (
          <p className="said">
            <Inline text={work.hold.reason} />
          </p>
        )}
        <p className="muted">
          No run starts until it is released. Events keep queueing.
        </p>
        {work.primary && (
          <div className="row-gap">
            <Confirm item={work.primary} className="btn btn-primary" />
          </div>
        )}
      </>
    );
  } else if (work.group === "attention") {
    // A panel that asks says it itself.
    if (work.acting.length === 0) title = work.label;
  } else if (work.group === "running") {
    title = "Running";
    body = last && (
      <p className="muted">
        {last.woke}. Started {ago(last.a, now)}.
      </p>
    );
  } else if (work.wait) {
    const { said, types = [], due } = work.wait;
    title = said || "Waiting";
    body = (
      <>
        {!said && work.summary && (
          <p className="said">
            <Inline text={work.summary} />
          </p>
        )}
        <p className="muted">
          {ended} {due ? `Times out ${clock(due, now)}.` : ""}{" "}
          {!said && "No wait condition recorded."}
        </p>
        {types.length > 1 && (
          <div className="wakes">
            <span className="muted">Wakes on</span>
            <ul>
              {types.map((t) => (
                <li key={t}>{t}</li>
              ))}
            </ul>
          </div>
        )}
        {work.primary && (
          <div className="row-gap">
            <Confirm item={work.primary} className="btn btn-primary" />
          </div>
        )}
      </>
    );
  } else if (work.idle) {
    title = last?.b && last.tone !== "fail" ? "Finished its turn" : "Idle";
    body = (
      <>
        {work.summary && (
          <p className="said">
            <Inline text={work.summary} />
          </p>
        )}
        <p className="muted">
          {ended} {work.idle}
        </p>
      </>
    );
  } else if (work.life.end) {
    title = `${stateOf(work)} ${ago(work.life.end, now)}`;
    body = work.summary && (
      <p className="said">
        <Inline text={work.summary} />
      </p>
    );
  } else {
    title = stateOf(work);
    body = (
      <>
        <p className="muted">
          {work.line}. {ended}
        </p>
        {work.primary && (
          <div className="row-gap">
            <Confirm item={work.primary} className="btn btn-primary" />
          </div>
        )}
      </>
    );
  }
  return (
    <>
      {(title || asks.length > 0) && (
        <Sheet>
          <div className="sheet-body now">
            {title && <h2 className="q">{title}</h2>}
            {body}
            {asks.map((a) => (
              <ActionForm
                key={actionKey(a, work.asked)}
                action={a}
                work={work.id}
              />
            ))}
          </div>
        </Sheet>
      )}
      {work.acting.map((p) => (
        <Sheet key={panelKey(p, work.asked)}>
          <div className="sheet-body">
            <PanelBody panel={p} work={work.id} />
          </div>
        </Sheet>
      ))}
    </>
  );
}

interface HistoryProps {
  work: Detail;
  now: number;
  open: string;
  onOpen: (key: string) => void;
  all: boolean;
  onAll: () => void;
}

/** Every run, latest first, with the waits between them. */
function History({ work, now, open, onOpen, all, onAll }: HistoryProps) {
  const from = all ? 0 : Math.max(0, work.runs.length - LATEST);
  const shown = work.runs.map((s, i) => [s, i] as const).slice(from);
  const last = work.runs.at(-1);
  const isOpen = !work.life.end;
  return (
    <>
      <ol className="story" data-rows="">
        {!last && (
          <li className="acts-note">
            {work.hold ? "Held before its first run." : "No runs yet."}
          </li>
        )}
        {isOpen && last && last.b > 0 && (
          <Gap ms={now - last.b} word={work.idle ? "Idle" : "Waiting"} />
        )}
        {shown.reverse().map(([s, i]) => {
          const before = work.runs[i - 1];
          return (
            <Entry
              key={keyOf(s)}
              s={s}
              turn={work.turns.find((t) => t.n === s.turn)}
              latest={work.runs[i + 1]?.turn !== s.turn}
              now={now}
              open={open === keyOf(s)}
              onOpen={() => onOpen(open === keyOf(s) ? "" : keyOf(s))}
              gap={before ? before.b && s.a - before.b : s.a - work.life.start}
              gapWord={before ? "Waited" : "Queued"}
            />
          );
        })}
      </ol>
      {from > 0 && (
        <div className="sheet-foot">
          <button type="button" className="link-btn" onClick={onAll}>
            Show {from} earlier
          </button>
        </div>
      )}
      {from === 0 && !!work.dropped && (
        <p className="sheet-foot quiet">
          {count(work.dropped, "earlier run")} no longer kept.
        </p>
      )}
    </>
  );
}

function Gap({ ms, word }: { ms: number; word: string }) {
  if (ms < 60_000) return null;
  // Taller for longer, by its logarithm: a week is not a thousand rows.
  const height = Math.min(96, Math.round(26 + 9 * Math.log2(ms / 60_000)));
  return (
    <li className="nap" style={{ minHeight: height }}>
      <span>
        {word} {long(ms)}
      </span>
    </li>
  );
}

interface EntryProps {
  s: Stretch;
  turn?: Turn;
  latest: boolean;
  now: number;
  open: boolean;
  onOpen: () => void;
  gap: number;
  gapWord: string;
}

function Entry({
  s,
  turn,
  latest,
  now,
  open,
  onOpen,
  gap,
  gapWord,
}: EntryProps) {
  const failed = s.tone === "fail";
  const live = !s.b;
  const pending = turn?.state === "pending";
  return (
    <>
      <li
        className={`woke is-${s.tone}${live ? " is-live" : ""}`}
        id={`run-${keyOf(s)}`}
        tabIndex={-1}
        data-row=""
        data-error={failed ? "" : undefined}
      >
        <time title={new Date(s.a).toLocaleString()}>{clock(s.a, now)}</time>
        <div>
          <h3 title={s.type}>{s.woke}</h3>
          {s.summary && (
            <p>
              <Inline text={s.summary} />
            </p>
          )}
          {failed && <FailureMore failure={s.failure} />}
          {s.then && <p>{s.then.replace(/^Waiting/, "Then waited")}</p>}
          {live && !s.summary && (
            <p>{pending ? "Starting." : "In progress."}</p>
          )}
          <div className="woke-f">
            {!pending && (
              <span>
                {live ? "Running" : "Ran"} {long((s.b || now) - s.a)}
              </span>
            )}
            {turn && !pending && (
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
          </div>
          {s.report && (
            <details className="report">
              <summary className="link-btn">Report</summary>
              {/* The server escaped the report's text (prose). */}
              <div
                className="prose"
                dangerouslySetInnerHTML={{ __html: s.report }}
              />
            </details>
          )}
          {turn && latest && (open || pending) && <Launches turn={turn} />}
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
      <Gap ms={gap} word={gapWord} />
    </>
  );
}

function Side({ work, now }: { work: Detail; now: number }) {
  const f = work.facts;
  const standing = work.extra.filter((a) => !a.awaited);
  return (
    <aside className="stack side" aria-label="Details">
      {standing.length > 0 && (
        <Sheet>
          <div className="sheet-body stack">
            {standing.map((a) => (
              <ActionForm
                key={actionKey(a, work.asked)}
                action={a}
                work={work.id}
              />
            ))}
          </div>
        </Sheet>
      )}
      {work.links.length > 0 && (
        <Sheet title="Links">
          <div className="sheet-body row-gap">
            {work.links.map((l) => (
              <Out key={l.url} className="btn" href={l.url}>
                {l.label}
              </Out>
            ))}
          </div>
        </Sheet>
      )}
      {work.related.length > 0 && (
        <Sheet title="Related Work" n={work.related.length}>
          <ul className="rows">
            {work.related.map((r) => (
              <li key={r.id} className="row wrow is-short">
                <Mark kind={r.kind} />
                <RowText row={r} />
              </li>
            ))}
          </ul>
        </Sheet>
      )}
      {work.panels.map((p) => (
        <Sheet key={panelKey(p, work.asked)}>
          <div className="sheet-body">
            <PanelBody panel={p} work={work.id} />
          </div>
        </Sheet>
      ))}
      <Sheet title="Details">
        <div className="sheet-body">
          <dl className="facts2">
            <Fact name="Scope">
              <a href={`/config?scope=${encodeURIComponent(work.scope)}`}>
                {f.scope_name}
              </a>
            </Fact>
            <Fact name="Runs with">
              {[f.binding, f.executor].filter(Boolean).join(", ")}
            </Fact>
            <Fact name="Opened">{clock(work.created, now)}</Fact>
            <Fact name="Cost">
              {f.cost &&
                `${f.cost}${f.reported < work.turns.length ? `, from ${f.reported} of ${work.turns.length} turns` : ""}`}
            </Fact>
          </dl>
          <details className="more-facts">
            <summary className="link-btn">IDs and routing</summary>
            <dl className="facts2">
              <Fact name="ID">
                <code>{work.id}</code> <Copy text={work.id} />
              </Fact>
              <Fact name="Kind">
                <code>{work.work_kind}</code>
              </Fact>
              <Fact name="State">
                {work.state}, revision {work.revision}
              </Fact>
              <Fact name="Owns">
                {work.keys.map((k) => (
                  <code key={k} className="block-code">
                    {k}
                  </code>
                ))}
              </Fact>
              <Fact name="Route">
                {[f.route, f.handler && `handler ${f.handler}`]
                  .filter(Boolean)
                  .join(", ")}
              </Fact>
              <Fact name="While running">{f.policy_text || f.policy}</Fact>
              <Fact name="Generation">{f.generation}</Fact>
            </dl>
            <a
              className="link-btn"
              href={`/config?scope=${encodeURIComponent(work.scope)}`}
            >
              Trace an event
            </a>
          </details>
        </div>
      </Sheet>
    </aside>
  );
}

function Fact({ name, children }: { name: string; children: React.ReactNode }) {
  if (!children || (Array.isArray(children) && children.length === 0))
    return null;
  return (
    <>
      <dt>{name}</dt>
      <dd>{children}</dd>
    </>
  );
}

export function Copy({ text }: { text: string }) {
  return (
    <button type="button" className="btn btn-quiet btn-xs" data-copy={text}>
      Copy
    </button>
  );
}
