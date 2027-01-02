// A Work's page: what was asked, what came of it, what happens next, and the
// conversation between.
import { useEffect, useState } from "react";
import { Events } from "./events.tsx";
import { Flow } from "./flow.tsx";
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
  takesText,
  openFor,
} from "./parts.tsx";
import type { Detail, Span } from "./types.ts";
import {
  Asked,
  Came,
  Clamped,
  Links,
  Part,
  MessageBox,
  Story,
} from "./story.tsx";
import {
  ago,
  clock,
  count,
  heldReason,
  long,
  spell,
  startingOn,
} from "./words.ts";

// The server's label, but what a decision or repair asks is on the page and a
// completed Work's list is Finished.
const stateOf = (w: Detail) =>
  w.group === "attention"
    ? "Needs you"
    : w.state === "completed"
      ? "Finished"
      : w.label;
export const keyOf = (s: { turn?: number; segment?: number }) =>
  `${s.turn}.${s.segment}`;

/** How many of the latest entries show before the earlier ones are asked for. */
export const LATEST = 30;

export function WorkPage({ work }: { work: Detail }) {
  const { view } = usePage();
  const now = view.now;
  const asked = Number(new URLSearchParams(location.search).get("turn")) || 0;
  const [open, setOpen] = useState(() => {
    const s = work.runs.findLast((r) => r.turn === asked);
    return s ? keyOf(s) : "";
  });
  const [chosen, setTab] = useState(
    () => new URLSearchParams(location.search).get("tab") ?? "",
  );
  const tabs = [
    { id: "", name: "Conversation" },
    ...(work.flow ? [{ id: "flow", name: "Flow" }] : []),
    { id: "events", name: "Events", n: work.events.length },
  ];
  const tab = tabs.some((t) => t.id === chosen) ? chosen : "";
  const [all, setAll] = useState(false);
  const show = (t: string) => {
    setTab(t);
    const u = new URL(location.href);
    if (t) u.searchParams.set("tab", t);
    else u.searchParams.delete("tab");
    history.replaceState(null, "", u);
  };
  const jump = (turn: number, segment: number) => {
    const i = work.story.findIndex(
      (r) => r.kind === "run" && r.turn === turn && r.segment === segment,
    );
    const s = work.story[i];
    if (!s) return;
    show("");
    if (i < work.story.length - LATEST) setAll(true);
    requestAnimationFrame(() => {
      const el = document.getElementById(`run-${keyOf(s)}`);
      el?.scrollIntoView({ block: "center" });
      // Its activity, when open already, may reach past the page's end.
      el?.querySelector(".acts")?.scrollIntoView({ block: "nearest" });
      el?.focus({ preventScroll: true });
    });
  };
  const openRun = (s: Span) => {
    setOpen(keyOf(s));
    jump(s.turn, s.segment);
  };
  // A link to one run opens it and shows it.
  useEffect(() => {
    const s = work.runs.findLast((r) => r.turn === asked);
    if (s) jump(s.turn, s.segment);
    // eslint-disable-next-line
  }, []);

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
            </a>
            {work.ref && ` ${work.ref}`}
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
      <div className="cols">
        <div className="stack">
          <Sheet className="parts">
            <Asked work={work} now={now} />
            <Came work={work} now={now} />
            <Now work={work} now={now} onOpen={openRun} />
          </Sheet>
          {work.acting.map((p) => (
            <Sheet key={panelKey(p, work.asked)}>
              <div className="sheet-body">
                <PanelBody panel={p} work={work.id} />
              </div>
            </Sheet>
          ))}
          <Sheet>
            <nav className="tabs2 in-sheet" aria-label="Show">
              {tabs.map((t) => (
                <button
                  key={t.id}
                  type="button"
                  className={`tab${tab === t.id ? " is-on" : ""}`}
                  aria-pressed={tab === t.id}
                  onClick={() => show(t.id)}
                >
                  {t.name}
                  {t.n !== undefined && (
                    <>
                      {" "}
                      <span>{t.n}</span>
                    </>
                  )}
                </button>
              ))}
            </nav>
            {tab === "flow" && work.flow ? (
              <Flow flow={work.flow} work={work.id} now={now} />
            ) : tab ? (
              <Events events={work.events} work={work.id} now={now} />
            ) : (
              <>
                <Story
                  work={work}
                  now={now}
                  open={open}
                  onOpen={setOpen}
                  all={all}
                  onAll={() => setAll(true)}
                />
                <MessageBox work={work} />
              </>
            )}
          </Sheet>
        </div>
        <Side work={work} now={now} onPick={(r) => jump(r.turn, r.segment)} />
      </div>
    </div>
  );
}

/** What happens next: what the Work is doing or waiting for, and what a
 * person can do about it. */
function Now({
  work,
  now,
  onOpen,
}: {
  work: Detail;
  now: number;
  onOpen: (s: Span) => void;
}) {
  const asks = work.extra.filter((a) => a.awaited);
  const last = work.runs.at(-1);
  const ended = last?.b ? `The last run ended ${ago(last.b, now)}.` : "";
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
  } else if (work.hold?.retried) {
    const { account, detail, ends, starts, carry_on = [] } = work.hold;
    title = `Held: ${heldReason(work.hold, now)}`;
    body = (
      <>
        {detail && (
          <p className="said">
            <Inline text={detail} />
          </p>
        )}
        <p className="muted">
          {account && `It signs in with ${account}. `}
          {!!ends && `Room is expected from ${clock(ends, now)}. `}
          {starts && `${starts} `}
          Events keep queueing.
        </p>
        <div className="row-gap">
          {carry_on.map((c) => (
            <Confirm key={c.label} item={c} className="btn" />
          ))}
          {work.primary && <Confirm item={work.primary} className="btn" />}
        </div>
        {carry_on.length > 0 && (
          <p className="muted">
            Another agent starts now, without the conversation so far.
          </p>
        )}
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
          {work.hold.starts || "No run starts until it is released."} Events
          keep queueing.
        </p>
        {work.primary && (
          <div className="row-gap">
            <Confirm item={work.primary} className="btn btn-primary" />
          </div>
        )}
      </>
    );
  } else if (work.ask) {
    const { text, body: words, at, links, dismiss } = work.ask;
    const here = !!work.message || work.extra.some(takesText);
    title = `The agent asked for ${work.ask.for} and is waiting for it`;
    body = (
      <>
        {words && (
          <>
            {!!at && (
              <p className="by">
                <b>The agent</b> {text} <time>{clock(at, now)}</time>
              </p>
            )}
            <Clamped html={words} />
          </>
        )}
        <Links links={links} />
        <p className="muted">
          {work.wait?.said ? `${work.wait.said}. ` : ""}
          {work.wait?.due
            ? `If nothing comes by ${clock(work.wait.due, now)}, the agent carries on anyway. `
            : ""}
          {work.idle} {here && "You can also reply in a message below."}
        </p>
        <div className="row-gap">
          <Confirm item={dismiss} className="btn" />
        </div>
      </>
    );
  } else if (work.group === "attention") {
    // A panel that asks says it itself.
    title = "It needs an answer from you";
  } else if (work.group === "running") {
    const turn = work.turns.find((t) => t.n === last?.turn);
    title = turn?.starting
      ? `An agent is ${startingOn(turn)}`
      : "An agent is working on it now";
    body = last && (
      <p className="muted">
        Started {ago(last.a, now)}.{" "}
        {turn && !turn.starting && !last.b && (
          <button
            type="button"
            className="link-btn"
            onClick={() => onOpen(last)}
          >
            View activity
          </button>
        )}
      </p>
    );
  } else if (work.wait) {
    const { said, types = [], due } = work.wait;
    title = said || "Waiting";
    body = (
      <>
        <p className="muted">
          {ended}{" "}
          {due
            ? `If nothing comes by ${clock(due, now)}, the agent carries on anyway.`
            : ""}
        </p>
        {types.length > 1 && (
          <div className="wakes">
            <span className="muted">Any of these starts it again</span>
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
    title =
      last?.b && last.tone !== "fail" ? "Nothing is left to do" : "Nothing yet";
    body = (
      <p className="muted">
        {ended} {work.idle}
      </p>
    );
  } else if (work.life.end) {
    title = `Nothing more. ${stateOf(work)} ${ago(work.life.end, now)}.`;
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
    <Part title="What happens next">
      {title && (
        <p className="q">
          <Inline text={title} />
        </p>
      )}
      {body}
      {asks.map((a) => (
        <ActionForm key={actionKey(a, work.asked)} action={a} work={work.id} />
      ))}
    </Part>
  );
}

function Side({
  work,
  now,
  onPick,
}: {
  work: Detail;
  now: number;
  onPick: (s: Span) => void;
}) {
  const f = work.facts;
  const life = work.life;
  const turns = work.runs.length + (work.dropped ?? 0);
  const standing = work.extra.filter((a) => !a.awaited && !takesText(a));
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
      <Sheet title="Time">
        <div className="sheet-body">
          <p>
            {turns === 0
              ? `Open for ${spell(openFor(life, now))}. No agent has run yet.`
              : `Agents ran ${long(life.ran)} of ${spell(openFor(life, now))}, in ${count(turns, "turn")}.`}
          </p>
          <Ribbon life={life} now={now} onPick={onPick} />
          <div className="life-ends">
            <span>{clock(life.start, now)}</span>
            <span>{life.end ? clock(life.end, now) : "now"}</span>
          </div>
        </div>
      </Sheet>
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
                `${f.cost}${f.reported < work.turns.length ? `, from ${f.reported} of ${work.turns.length} runs` : ""}`}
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
