// The Work list.
import { useEffect, useRef, useState } from "react";
import { usePage } from "./page.ts";
import {
  Confirm,
  FormFields,
  Head,
  Inline,
  Mark,
  Menu,
  Problems,
  Ribbon,
  openFor,
} from "./parts.tsx";
import type { List, Row, Tab } from "./types.ts";
import { count, long, missed, share, tally, unreadWork } from "./words.ts";

export function WorkList({ list }: { list: List }) {
  const { view, busy } = usePage();
  const [picked, setPicked] = useState<ReadonlySet<string>>(new Set());
  const rows = list.groups.flatMap((g) => g.rows);
  // Work that has left the list is no longer selected.
  const chosen = rows.filter((r) => picked.has(r.id));
  const pick = (id: string) =>
    setPicked((was) => {
      const next = new Set(was);
      if (!next.delete(id)) next.add(id);
      return next;
    });
  return (
    <div className="page">
      <Head title="Work">{list.start && <StartWork />}</Head>
      <Problems />
      <Toolbar list={list} />
      <div
        className={`sheet worklist${chosen.length ? " is-selecting" : ""}`}
        data-rows=""
        aria-busy={busy}
      >
        {list.groups.map((g) => (
          <section key={g.key} aria-label={g.label || "Work"}>
            {g.label && (
              <h2 className="sheet-title">
                {g.label}
                <span>{g.n}</span>
              </h2>
            )}
            <ul className="rows">
              {g.rows.map((r) => (
                <WorkRow
                  key={r.id}
                  row={r}
                  now={view.now}
                  picked={picked.has(r.id)}
                  onPick={() => pick(r.id)}
                />
              ))}
            </ul>
          </section>
        ))}
        {list.empty && <Empty list={list} />}
        {list.more && (
          <div className="sheet-foot">
            <span className="quiet">
              {list.shown} of {list.closed.toLocaleString("en-GB")} finished
            </span>
            <Go href={list.more} className="btn">
              Show more
            </Go>
          </div>
        )}
      </div>
      {rows.length > 0 && (
        <p className="total">
          Total: open {long(list.open_for)}, agents ran {long(list.ran)} (
          {share(list.ran, list.open_for)}).
        </p>
      )}
      <Bulk rows={chosen} onClear={() => setPicked(new Set())} />
    </div>
  );
}

export function StartWork() {
  return (
    <a className="btn btn-primary" href="/work/start">
      Start Work
    </a>
  );
}

/** A link to another state of this page, shown without loading it. One to
 * another page loads that page. */
export function Go({
  href,
  className,
  on,
  children,
}: {
  href: string;
  className?: string;
  on?: boolean;
  children: React.ReactNode;
}) {
  const { go } = usePage();
  return (
    <a
      href={href}
      className={className}
      aria-current={on ? "true" : undefined}
      onClick={(e) => {
        if (e.button || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey)
          return;
        if (new URL(href, location.href).pathname !== location.pathname) return;
        e.preventDefault();
        go(href);
      }}
    >
      {children}
    </a>
  );
}

const optional = new Set(["Queued", "Idle", "Held"]);

/** The Work list's tabs, which Needs you shows too when it is one of them. */
export function StateTabs({ tabs }: { tabs: Tab[] }) {
  return (
    <Tabs
      label="State"
      tabs={tabs.filter((t) => t.n > 0 || t.on || !optional.has(t.label))}
    />
  );
}

function Toolbar({ list }: { list: List }) {
  const { go } = usePage();
  const set = list.filters.filter((f) => f.any !== undefined && f.value).length;
  const [open, setOpen] = useState(set > 0);
  const change = (name: string, value: string, replace = false) => {
    const u = new URL(location.href);
    if (value) u.searchParams.set(name, value);
    else u.searchParams.delete(name);
    u.searchParams.delete("more");
    go(u.pathname + u.search, replace);
  };
  return (
    <>
      <div className="toolbar2">
        <StateTabs tabs={list.tabs} />
        <div className="tools">
          <Search query={list.query} onSearch={(q) => change("q", q, true)} />
          <button
            type="button"
            className="btn"
            aria-expanded={open}
            onClick={() => setOpen(!open)}
          >
            Filter{set > 0 && ` (${set})`}
          </button>
        </div>
      </div>
      {list.waiting && <Tabs label="Waiting for" tabs={list.waiting} small />}
      {open && (
        <div className="filters">
          {list.filters.map((f) => (
            <label key={f.name} className="filter">
              <span>{f.label}</span>
              <select
                value={f.opts.find((o) => o.on)?.v ?? ""}
                onChange={(e) => change(f.name, e.target.value)}
              >
                {f.any !== undefined && <option value="">{f.any}</option>}
                {f.opts.map((o) => (
                  <option key={o.v} value={o.v}>
                    {o.label}
                  </option>
                ))}
              </select>
            </label>
          ))}
          {list.tokens && (
            <Go href={list.clear} className="link-btn">
              Clear all
            </Go>
          )}
        </div>
      )}
    </>
  );
}

function Tabs({
  tabs,
  label,
  small,
}: {
  tabs: Tab[];
  label: string;
  small?: boolean;
}) {
  return (
    <nav className={`tabs2${small ? " is-small" : ""}`} aria-label={label}>
      {tabs.map((t) => (
        <Go
          key={t.label}
          href={t.href}
          on={t.on}
          className={`tab${t.on ? " is-on" : ""}`}
        >
          {t.label}
          {!t.unread && (
            <>
              {" "}
              <span>{t.n.toLocaleString("en-GB")}</span>
            </>
          )}
        </Go>
      ))}
    </nav>
  );
}

function Search({
  query,
  onSearch,
}: {
  query: string;
  onSearch: (q: string) => void;
}) {
  const [text, setText] = useState(query);
  const sent = useRef(query);
  // Back, Clear all and a removed filter change the query under the field.
  useEffect(() => {
    if (query !== sent.current) {
      sent.current = query;
      setText(query);
    }
  }, [query]);
  const send = (q: string) => {
    if (q === sent.current) return;
    sent.current = q;
    onSearch(q);
  };
  useEffect(() => {
    const timer = setTimeout(() => send(text.trim()), 250);
    return () => clearTimeout(timer);
  });
  return (
    <form
      role="search"
      onSubmit={(e) => {
        e.preventDefault();
        send(text.trim());
      }}
    >
      <input
        type="search"
        className="find"
        placeholder="Search"
        aria-label="Search Work"
        value={text}
        data-search=""
        onChange={(e) => setText(e.target.value)}
        onKeyDown={(e) => e.key === "Escape" && e.currentTarget.blur()}
      />
    </form>
  );
}

function WorkRow({
  row,
  now,
  picked,
  onPick,
}: {
  row: Row;
  now: number;
  picked: boolean;
  onPick: () => void;
}) {
  return (
    <li className={`row wrow${picked ? " is-picked" : ""}`} data-row="">
      <span className="row-mark">
        <Mark kind={row.kind} />
        <input
          type="checkbox"
          checked={picked}
          onChange={onPick}
          aria-label={`Select ${row.title}`}
        />
      </span>
      <RowText row={row} />
      <div className="row-life">
        <Ribbon life={row.life} now={now} />
        <span>
          {long(openFor(row.life, now))} open, {long(row.life.ran)} run
        </span>
      </div>
      <div className="row-act">
        {row.primary && <Confirm item={row.primary} className="btn btn-sm" />}
        <Menu row={row} />
      </div>
    </li>
  );
}

/** What a Work is and what it is doing, linked to its page. */
export function RowText({ row }: { row: Row }) {
  const what =
    ["failed", "cancelled", "repair", "idle", "asked"].includes(row.kind) &&
    row.line !== row.label
      ? `${row.label}. `
      : "";
  return (
    <div className="row-text">
      <a
        className="row-t"
        href={`/work?id=${encodeURIComponent(row.id)}`}
        data-open=""
      >
        <Inline text={row.title} />
      </a>
      {(row.line || what) && (
        <p className="row-d">
          {what}
          <Inline text={row.line} />
        </p>
      )}
      <p className="row-m">
        {[row.scope_name, row.ref].filter(Boolean).join(" ")}
        {row.requester && `, from ${row.requester}`}
      </p>
    </div>
  );
}

/** Reads the page again now, as the person asked. */
export function Retry() {
  const { go } = usePage();
  return (
    <button
      type="button"
      className="btn"
      onClick={() => go(location.pathname + location.search, true)}
    >
      Try again
    </button>
  );
}

function Empty({ list }: { list: List }) {
  // What is said of the rest of the Work leaves out what couldn't be read,
  // so it says that too.
  const unread = unreadWork(list.unread);
  if (list.empty === "unread")
    return (
      <div className="empty-box">
        <h2>{unread}</h2>
        <Retry />
      </div>
    );
  if (list.empty === "nowork")
    return (
      <div className="empty-box">
        <h2>No Work yet</h2>
        <p>
          New issues, messages and schedules appear here. An agent runs only
          when an event wakes its Work.
        </p>
        <a className="btn" href="/config">
          Trace an event
        </a>
      </div>
    );
  if (list.empty === "calm")
    return (
      <div className="empty-box">
        <Mark kind="completed" size={18} />
        <h2>Nothing needs you</h2>
      </div>
    );
  // A ?g= the list doesn't know has no name.
  const state = list.state || "in this state";
  if (list.empty === "nostate") {
    const open = list.faceted - list.closed;
    const finished = list.tabs.find((t) => t.label === "Finished");
    return (
      <div className="empty-box">
        <h2>
          {state === "finished"
            ? "Nothing has finished"
            : `Nothing is ${state}`}
        </h2>
        {(list.faceted > 0 || unread) && (
          <p>
            {tally(open, list.closed)} {unread && `${unread}.`}
          </p>
        )}
        <div className="row-gap">
          {unread && <Retry />}
          {list.faceted > 0 &&
            (open === 0 && finished ? (
              <Go href={finished.href} className="btn">
                Show finished
              </Go>
            ) : (
              <Go href={list.all} className="btn">
                Show every state
              </Go>
            ))}
        </div>
      </div>
    );
  }
  return (
    <div className="empty-box">
      <h2>Nothing matches</h2>
      <p>
        {list.faceted > 0
          ? `${count(list.faceted, "Work item")} ${list.faceted === 1 ? "matches" : "match"} the filters, but ${missed(list.faceted, state)}.`
          : unread
            ? `No ${list.unread === "finished" ? "open" : "finished"} Work matches the filters.`
            : "The filters exclude everything."}{" "}
        {unread && `${unread}.`}
      </p>
      <div className="row-gap">
        {unread && <Retry />}
        <Go href={list.clear} className="btn">
          Clear filters
        </Go>
        {list.faceted > 0 && (
          <Go href={list.all} className="btn">
            Show every state
          </Go>
        )}
      </div>
    </div>
  );
}

/** Hold or release every selected Work that can take it. */
function Bulk({ rows, onClear }: { rows: Row[]; onClear: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [kind, setKind] = useState<"hold" | "release">("hold");
  // What was selected when the dialog opened: a refresh must not change what
  // the person is confirming.
  const [asked, setAsked] = useState<Row[] | null>(null);
  const can = (k: string) =>
    rows.filter((r) => (k === "hold" ? r.holdable : r.held));
  const total = asked ?? rows;
  const list = total.filter((r) => (kind === "hold" ? r.holdable : r.held));
  const verb = kind === "hold" ? "Hold" : "Release";
  const skipped = total.length - list.length;
  const ask = (k: "hold" | "release") => {
    setKind(k);
    setAsked(rows);
    dialog.current?.showModal();
  };
  if (rows.length === 0 && !asked) return null;
  return (
    <div className="bulk" role="region" aria-label="Selected Work">
      <b>{rows.length} selected</b>
      <button
        type="button"
        className="btn"
        disabled={!can("hold").length}
        onClick={() => ask("hold")}
      >
        Hold
      </button>
      <button
        type="button"
        className="btn"
        disabled={!can("release").length}
        onClick={() => ask("release")}
      >
        Release
      </button>
      <button type="button" className="btn" onClick={onClear}>
        Clear
      </button>
      <dialog
        className="dialog"
        ref={dialog}
        aria-labelledby="bulk-title"
        onClose={() => setAsked(null)}
      >
        <form
          className="dialog-body"
          method="post"
          action={`/work/bulk/${kind}`}
        >
          <FormFields values={{}} />
          <header className="dialog-head">
            <h2 id="bulk-title">
              {verb} {count(list.length, "Work item")}
            </h2>
            <button
              type="button"
              className="btn btn-quiet btn-icon"
              data-close=""
              aria-label="Close"
            >
              ✕
            </button>
          </header>
          <ul className="bulk-list">
            {list.map((r) => (
              <li key={r.id}>
                <input type="hidden" name="work" value={r.id} />
                <Mark kind={r.kind} /> <Inline text={r.title} />
              </li>
            ))}
          </ul>
          {skipped > 0 && (
            <p className="note">
              {skipped} skipped:{" "}
              {kind === "hold"
                ? "running, finished or already held."
                : "not held."}
            </p>
          )}
          {kind === "hold" && (
            <>
              <p className="note">
                Held Work starts no runs. Events keep queueing.
              </p>
              <label className="field">
                <span>Reason</span>
                <input name="reason" autoComplete="off" />
              </label>
            </>
          )}
          <footer className="dialog-foot">
            <button type="button" className="btn" data-close="">
              Cancel
            </button>
            <button className="btn btn-primary">{verb}</button>
          </footer>
        </form>
      </dialog>
    </div>
  );
}
