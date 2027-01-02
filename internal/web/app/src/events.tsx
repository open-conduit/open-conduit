// Every Event a Work recorded, with how routing handled it.
import type { ReactNode } from "react";
import { usePage } from "./page.ts";
import { FormFields } from "./parts.tsx";
import type { Event } from "./types.ts";
import { clock } from "./words.ts";
import { Copy } from "./work.tsx";

export function Events({
  events,
  work,
  now,
}: {
  events: Event[];
  work: string;
  now: number;
}) {
  const asked = new URLSearchParams(location.search).get("event");
  if (events.length === 0)
    return <p className="sheet-body quiet">No events recorded.</p>;
  return (
    <ol className="ev-list">
      {events.toReversed().map((e) => (
        <li key={e.id}>
          <details open={e.id === asked || undefined}>
            <summary>
              <time>{clock(e.at, now)}</time>
              <span className="ev-what">
                <b>{e.woke}</b> <code>{e.type}</code>
              </span>
              <span className="quiet">
                {e.effect}
                {e.turn ? `, turn ${e.turn}` : ""}
              </span>
            </summary>
            <Routing event={e} work={work} now={now} />
          </details>
        </li>
      ))}
    </ol>
  );
}

function Routing({
  event: e,
  work,
  now,
}: {
  event: Event;
  work: string;
  now: number;
}) {
  const { view } = usePage();
  const r = e.route;
  const control = (name: string, label: string) => (
    <form method="post" action={`/events/${name}`}>
      <FormFields values={{ work, event: e.id }} />
      <button className="btn btn-sm">{label}</button>
    </form>
  );
  const route = r?.route
    ? [
        `route ${r.route}`,
        r.binding && `binding ${r.binding}`,
        r.policy && `policy ${r.policy}`,
        r.generation && `generation ${r.generation}`,
      ]
        .filter(Boolean)
        .join(", ")
    : r
      ? `not routed as input${r.disposition ? ` (${r.disposition})` : ""}`
      : "This daemon does not explain routing in lists.";
  return (
    <dl className="facts2 ev-detail">
      <Line name="Content">{e.erased}</Line>
      <Line name="Routing">{route}</Line>
      <Line name="Why">{r?.reason}</Line>
      <Line name="Route says">{r?.handler_reason}</Line>
      <Line name="Display">
        {r?.display_refused && `dropped: ${r.display_refused}`}
      </Line>
      <Line name="Route error">
        {r?.error && <pre className="code-block is-error">{r.error}</pre>}
      </Line>
      <Line name="Attempts">{r?.attempts}</Line>
      <Line name="Declined by">
        {r?.refusals && r.refusals.length > 0 && (
          <ul className="plain">
            {r.refusals.map((x) => (
              <li key={x.route}>
                <code>{x.route}</code>: {x.reason || "no reason given"}
              </li>
            ))}
          </ul>
        )}
      </Line>
      <Line name="Source">
        <code>{e.source}</code>, accepted {clock(e.received_at, now)}
      </Line>
      <Line name="By">{e.actor && <code>{e.actor}</code>}</Line>
      <Line name="Event ID">
        <code>{e.id}</code> <Copy text={e.id} />
      </Line>
      {!view.no_shell && (
        <Line name="CLI">
          <code>open-conduit events chain {e.id}</code>
        </Line>
      )}
      {(e.skip || e.reroute) && (
        <Line name="Control">
          <span className="row-gap">
            {e.skip && control("skip", "Skip")}
            {e.reroute &&
              control("reroute", e.skip ? "Route now" : "Route again")}
          </span>
        </Line>
      )}
    </dl>
  );
}

function Line({ name, children }: { name: string; children: ReactNode }) {
  if (!children) return null;
  return (
    <>
      <dt>{name}</dt>
      <dd>{children}</dd>
    </>
  );
}
