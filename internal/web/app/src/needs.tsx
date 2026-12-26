// Needs you: what is blocked on a person.
import { Retry, RowText, StartWork, StateTabs } from "./list.tsx";
import { usePage } from "./page.ts";
import {
  actionKey,
  ActionForm,
  Confirm,
  FailureMore,
  Head,
  Inline,
  Mark,
  PanelBody,
  panelKey,
  Problems,
  Sheet,
} from "./parts.tsx";
import type { Needs, Row } from "./types.ts";
import { clock, long, unreadWork } from "./words.ts";

export function NeedsYou({ needs }: { needs: Needs }) {
  const { view } = usePage();
  const blocked =
    needs.decisions.length + needs.asks.length + needs.repairs.length;
  return (
    <div className="page">
      {/* As a tab of the Work list, its head is the list's height, so the tabs
          stay where they are. */}
      <Head title="Needs you">{needs.start && <StartWork />}</Head>
      <Problems />
      {needs.tabs && (
        <div className="toolbar2">
          <StateTabs tabs={needs.tabs} />
        </div>
      )}
      <div className="stack narrow-col">
        {needs.decisions.map((d) => (
          <Sheet key={d.id}>
            <div className="sheet-body stack">
              <Blocked row={d} now={view.now} />
              {d.panels.map((p) => (
                <PanelBody key={panelKey(p, d.asked)} panel={p} work={d.id} />
              ))}
              {d.extra.map((a) => (
                <ActionForm
                  key={actionKey(a, d.asked)}
                  action={a}
                  work={d.id}
                />
              ))}
            </div>
          </Sheet>
        ))}
        {needs.asks.map((a) => (
          <Sheet key={a.id}>
            <div className="sheet-body stack">
              <Blocked row={a} now={view.now} />
              <div>
                <h2 className="q">{a.label}</h2>
                {a.line !== a.label && (
                  <p className="said">
                    <Inline text={a.line} />
                  </p>
                )}
              </div>
              <div className="row-gap">
                {a.primary && (
                  <a className="btn btn-primary" href={a.primary.href}>
                    {a.primary.label}
                  </a>
                )}
                {a.dismiss && <Confirm item={a.dismiss} className="btn" />}
              </div>
            </div>
          </Sheet>
        ))}
        {needs.repairs.map((r) => (
          <Sheet key={r.id}>
            <div className="sheet-body stack">
              <Blocked row={r} now={view.now} />
              <div>
                <h2 className="q">{r.label}</h2>
                <p className="said">
                  <Inline text={r.line} />
                </p>
                <FailureMore failure={r.failure} />
              </div>
              <div className="row-gap">
                {r.primary && (
                  <Confirm item={r.primary} className="btn btn-primary" />
                )}
                <a className="btn" href={r.history}>
                  View history
                </a>
              </div>
            </div>
          </Sheet>
        ))}
        {needs.unread && (
          <Sheet>
            <div className="empty-box">
              <h2>{unreadWork("open")}</h2>
              <Retry />
            </div>
          </Sheet>
        )}
        {blocked === 0 && !needs.unread && (
          <Sheet>
            <div className="empty-box">
              <Mark kind="completed" size={18} />
              <h2>All clear</h2>
              {!needs.tabs && (
                <a className="btn" href="/">
                  View Work
                </a>
              )}
            </div>
          </Sheet>
        )}
        {needs.held.length > 0 && (
          <Sheet title="Held" n={needs.held.length}>
            <ul className="rows">
              {needs.held.map((h) => (
                <li key={h.id} className="row wrow is-short">
                  <Mark kind="held" />
                  <RowText
                    row={{ ...h, line: h.reason || "No reason given" }}
                  />
                  <div className="row-act">
                    <Confirm
                      item={{ label: "Release", href: h.release }}
                      className="btn btn-sm"
                    />
                  </div>
                </li>
              ))}
            </ul>
          </Sheet>
        )}
        {needs.watch.length > 0 && (
          <Sheet title="Waiting a long time" n={needs.watch.length}>
            <ul className="rows">
              {needs.watch.map((w) => (
                <li key={w.id} className="row wrow is-short">
                  <Mark kind={w.kind} />
                  <RowText row={w} />
                  <span className="row-side">{long(view.now - w.since)}</span>
                </li>
              ))}
            </ul>
          </Sheet>
        )}
        {needs.receipts.length > 0 && (
          <Sheet title="Your changes" n={needs.receipts.length}>
            <ul className="rows">
              {needs.receipts.map((r, i) => (
                <li key={i} className="row is-short">
                  <Mark kind="completed" />
                  <div className="row-text">
                    <p>
                      {r.summary}
                      {r.href && (
                        <>
                          {" on "}
                          <a href={r.href}>{r.work || "the Work"}</a>
                        </>
                      )}
                    </p>
                    <details className="api-call">
                      <summary>API call</summary>
                      <code>{r.call}</code>
                      {r.event && <code>event {r.event}</code>}
                    </details>
                  </div>
                  <span className="row-side">{clock(r.at, view.now)}</span>
                </li>
              ))}
            </ul>
          </Sheet>
        )}
      </div>
    </div>
  );
}

function Blocked({ row, now }: { row: Row; now: number }) {
  return (
    <div className="blocked">
      <Mark kind={row.kind} />
      <a href={`/work?id=${encodeURIComponent(row.id)}`}>
        <Inline text={row.title} />
      </a>
      <span className="quiet">
        {[row.scope_name, row.ref].filter(Boolean).join(" ")}
        {row.since > 0 && `, blocked ${long(now - row.since)}`}
      </span>
    </div>
  );
}
