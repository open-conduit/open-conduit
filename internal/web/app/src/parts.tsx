// What every page is built from.
import type { ReactNode } from "react";
import { usePage } from "./page.ts";
import type {
  Action,
  Failure,
  Life,
  MenuItem,
  Panel,
  Row,
  Span,
} from "./types.ts";
import { long, providerName } from "./words.ts";

/** A state as a shape and a colour, never colour alone (marks.go). */
export function Mark({ kind, size = 12 }: { kind: string; size?: number }) {
  const c = 6;
  const shape: Record<string, [string, ReactNode]> = {
    decision: [
      "signal",
      <path d="M6 .5 11.5 6 6 11.5.5 6Z" fill="currentColor" />,
    ],
    repair: [
      "signal",
      <>
        <path
          d="M6 1.4 10.6 6 6 10.6 1.4 6Z"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.8"
        />
        <circle cx={c} cy={c} r="1.4" fill="currentColor" />
      </>,
    ],
    running: [
      "run",
      <>
        <circle
          cx={c}
          cy={c}
          r="5.5"
          fill="none"
          stroke="currentColor"
          strokeOpacity=".35"
          className="pulse"
        />
        <circle cx={c} cy={c} r="3.3" fill="currentColor" />
      </>,
    ],
    queued: [
      "muted",
      <circle
        cx={c}
        cy={c}
        r="5"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.4"
        strokeDasharray="2 1.6"
      />,
    ],
    idle: [
      "muted",
      <circle
        cx={c}
        cy={c}
        r="5"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.4"
      />,
    ],
    waiting: [
      "wait",
      <>
        <circle
          cx={c}
          cy={c}
          r="5.1"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.4"
        />
        <path d="M6 .9A5.1 5.1 0 0 0 6 11.1Z" fill="currentColor" />
      </>,
    ],
    held: [
      "held",
      <>
        <rect x="1.5" y="1.5" width="9" height="9" fill="currentColor" />
        <path
          d="M4.5 3.5v5M7.5 3.5v5"
          stroke="var(--sheet)"
          strokeWidth="1.4"
        />
      </>,
    ],
    completed: [
      "done",
      <path
        d="M1.5 6.5 5 9.5 10.8 2.2"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.7"
        strokeLinecap="square"
      />,
    ],
    failed: [
      "fail",
      <path d="M2 2 10 10M10 2 2 10" stroke="currentColor" strokeWidth="1.9" />,
    ],
    cancelled: [
      "muted",
      <>
        <circle
          cx={c}
          cy={c}
          r="5"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.4"
        />
        <path d="M2.6 9.4 9.4 2.6" stroke="currentColor" strokeWidth="1.4" />
      </>,
    ],
  };
  shape.asked = shape.review = shape.decision!;
  const [tone, body] = shape[kind] ?? ["muted", null];
  return (
    <svg
      className={`mark mark-${tone}`}
      width={size}
      height={size}
      viewBox="0 0 12 12"
      aria-hidden="true"
    >
      {body}
    </svg>
  );
}

/** Text with its `code` spans. */
export function Inline({ text }: { text: string }) {
  const parts = text.split("`");
  if (parts.length < 3) return text;
  return parts.map((p, i) =>
    i % 2 === 1 && i < parts.length - 1 && p ? (
      <code key={i}>{p}</code>
    ) : i % 2 === 1 ? (
      `\`${p}`
    ) : (
      p
    ),
  );
}

export function Head({
  title,
  sub,
  crumb,
  children,
}: {
  title: ReactNode;
  sub?: ReactNode;
  crumb?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <header className="page-head">
      <div>
        {crumb}
        <h1>{title}</h1>
        {sub && <p className="page-sub">{sub}</p>}
      </div>
      {children && <div className="head-act">{children}</div>}
    </header>
  );
}

export function Sheet({
  title,
  n,
  className = "",
  children,
}: {
  title?: string;
  n?: number;
  className?: string;
  children: ReactNode;
}) {
  return (
    <section className={`sheet ${className}`}>
      {title && (
        <h2 className="sheet-title">
          {title}
          {n !== undefined && <span>{n}</span>}
        </h2>
      )}
      {children}
    </section>
  );
}

/** The confirmation a control opens: app.js shows it as a dialog. */
export function Confirm({
  item,
  className = "btn",
}: {
  item: MenuItem;
  className?: string;
}) {
  const opens = item.href?.startsWith("/work/confirm");
  return (
    <a
      className={className}
      href={item.href}
      data-action-dialog={opens ? "" : undefined}
    >
      {item.label}
    </a>
  );
}

export function Menu({ row, label }: { row: Row; label?: string }) {
  const item = (m: MenuItem) => {
    const cls = `menu-item${m.destructive ? " is-destructive" : ""}`;
    return m.href ? (
      <a
        key={m.label}
        role="menuitem"
        className={cls}
        href={m.href}
        data-action-dialog=""
      >
        <span className="menu-label">{m.label}</span>
        {m.note && <span className="menu-hint">{m.note}</span>}
      </a>
    ) : (
      <span key={m.label} role="menuitem" aria-disabled="true" className={cls}>
        <span className="menu-label">{m.label}</span>
        <span className="menu-why">{m.note}</span>
      </span>
    );
  };
  const parts = [
    row.menu.filter((m) => m.extension),
    row.menu.filter((m) => !m.extension && !m.destructive),
    row.menu.filter((m) => m.destructive),
  ].filter((p) => p.length > 0);
  return (
    <details className="menu-wrap">
      <summary
        className={`btn menu-trigger${label ? "" : " btn-quiet"}`}
        aria-haspopup="menu"
        aria-label={`Actions for ${row.title}`}
      >
        {label ?? (
          <span className="kebab" aria-hidden="true">
            ⋯
          </span>
        )}
      </summary>
      <div role="menu" className="menu menu-end">
        {parts.map((p, i) => (
          <div key={i} role="none" className="menu-part">
            {p.map(item)}
          </div>
        ))}
      </div>
    </details>
  );
}

/** A Work's time to scale: filled where an agent ran, a line where it waited. */
export function Ribbon({
  life,
  now,
  onPick,
}: {
  life: Life;
  now: number;
  onPick?: (s: Span) => void;
}) {
  const end = life.end || now;
  const total = Math.max(1, end - life.start);
  const at = (t: number) =>
    Math.min(100, Math.max(0, ((t - life.start) / total) * 100));
  return (
    <div
      className={`life${onPick ? " life-big" : ""}`}
      aria-hidden={onPick ? undefined : true}
    >
      {life.spans.map((s, i) => {
        const left = at(s.a);
        const style = {
          left: `min(${left.toFixed(2)}%, calc(100% - 3px))`,
          width: `max(3px, ${(at(s.b || end) - left).toFixed(2)}%)`,
        };
        const cls = `is-${s.tone}${s.b ? "" : " is-live"}`;
        if (!onPick) return <i key={i} className={cls} style={style} />;
        const label = `Run ${i + 1}, ${long((s.b || now) - s.a)}`;
        return (
          <button
            key={i}
            type="button"
            className={cls}
            style={style}
            title={label}
            aria-label={label}
            onClick={() => onPick(s)}
          />
        );
      })}
    </div>
  );
}

export const openFor = (l: Life, now: number) =>
  Math.max(0, (l.end || now) - l.start);

/** The fields every form that changes something carries. */
export function FormFields({ values }: { values: Record<string, string> }) {
  const { view } = usePage();
  return (
    <>
      {Object.entries({ csrf: view.csrf, back: view.back, ...values }).map(
        ([k, v]) => (
          <input key={k} type="hidden" name={k} value={v} />
        ),
      )}
    </>
  );
}

/** What an executor said about a failure beyond its summary. */
export function FailureMore({ failure }: { failure?: Failure }) {
  if (!failure) return null;
  return (
    <>
      {failure.detail && (
        <p className="fail-detail">
          <code>{failure.detail}</code>
        </p>
      )}
      {failure.remedy && <p className="fail-remedy">{failure.remedy}</p>}
    </>
  );
}

/** One extension action: a button, or the input it asks for and a button.
 * A choice is picked first and sent second, since an action can't be taken
 * back. */
export function ActionForm({ action, work }: { action: Action; work: string }) {
  const hint =
    action.prompt && action.prompt !== action.label
      ? `${action.label}: ${action.prompt}`
      : action.label;
  const target = { work, provider: action.provider, action: action.id };
  if (action.secret) {
    const id = `secret-${action.id}`;
    return (
      <form
        method="post"
        action="/actions/secret"
        className="xaction"
        encType="multipart/form-data"
        autoComplete="off"
      >
        <FormFields values={target} />
        <label className="field">
          <span>{hint}</span>
          <input
            name="value"
            type="password"
            autoComplete="new-password"
            aria-describedby={id}
          />
        </label>
        <label className="field">
          <span>
            Or choose a file, for a multi-line value such as a private key
          </span>
          <input name="value_file" type="file" aria-describedby={id} />
        </label>
        <div>
          <button className="btn btn-primary">Store secret</button>
        </div>
        <p className="xaction-note" id={id}>
          Stored as <code>{action.secret}</code>. The agent sees only that name.
          If it is already stored, leave both empty to use it.
        </p>
      </form>
    );
  }
  let body: ReactNode = (
    <div>
      <button className="btn btn-primary">{action.label}</button>
    </div>
  );
  if (action.prompt && action.choices?.length) {
    body = (
      <>
        <p className="xaction-label">{hint}</p>
        <div className="xchoices" role="radiogroup" aria-label={action.label}>
          {action.choices.map((c) => (
            <label key={c} className="xchoice">
              <input type="radio" name="input" value={c} required />
              <span>{c}</span>
            </label>
          ))}
        </div>
        <div>
          <button className="btn btn-primary">Send</button>
        </div>
      </>
    );
  } else if (action.prompt) {
    body = (
      <label className="field">
        <span>{hint}</span>
        <span className="xaction-row">
          <input name="input" required autoComplete="off" />
          <button className="btn btn-primary">Send</button>
        </span>
      </label>
    );
  }
  return (
    <form method="post" action="/actions" className="xaction">
      <FormFields values={{ ...target, label: action.label }} />
      {body}
    </form>
  );
}

/** Whether an action a person may take at any time asks for words of their
 * own: a box to write to the Work, by its extension (story.go). */
export const takesText = (a: Action) =>
  !a.awaited && !!a.prompt && !a.choices?.length && !a.secret;

/**
 * A panel's key: the panel, and when it asks a person something, what it
 * asks and when. A new question is a new form, so an answer picked for one is
 * never sent to the next.
 */
export function panelKey(p: Panel, asked = ""): string {
  const actions = p.sections.flatMap((s) => s.actions ?? []);
  const id = `${p.provider} ${p.id}`;
  if (!actions.some((a) => a.awaited)) return id;
  const texts = p.sections.map((s) => [s.title, s.text]);
  return JSON.stringify([id, asked, p.title, texts, actions]);
}

/** The key of an action no panel shows, by the same rule. */
export const actionKey = (a: Action, asked = "") =>
  JSON.stringify([a, a.awaited ? asked : ""]);

/** What an extension shows on a Work, drawn from its data. */
export function PanelBody({ panel, work }: { panel: Panel; work: string }) {
  return (
    <div className="xpanel">
      <h2 className="q">{panel.title}</h2>
      {panel.sections.map((s, i) => (
        <div key={i} className="xpanel-section">
          {s.title && <h3>{s.title}</h3>}
          {s.text && (
            <div className="xpanel-text">
              {s.text
                .split("\n\n")
                .filter((p) => p.trim())
                .map((p, k) => (
                  <p key={k}>{p.trim()}</p>
                ))}
            </div>
          )}
          {s.fields && s.fields.length > 0 && (
            <dl className="xpanel-fields">
              {s.fields.map((f) => (
                <div key={f.name}>
                  <dt>{f.name}</dt>
                  <dd>{f.value}</dd>
                </div>
              ))}
            </dl>
          )}
          {s.table && (
            <div className="scroll-x">
              <table className="xpanel-table">
                <thead>
                  <tr>
                    {s.table.columns.map((c) => (
                      <th key={c}>{c}</th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {(s.table.rows ?? []).map((r, k) => (
                    <tr key={k}>
                      {r.map((c, j) => (
                        <td key={j}>{c}</td>
                      ))}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
          {s.links && s.links.length > 0 && (
            <p className="xpanel-links">
              {s.links.map((l) => (
                <Out key={l.url} href={l.url}>
                  {l.label}
                </Out>
              ))}
            </p>
          )}
          {s.actions?.map((a) => (
            <ActionForm key={JSON.stringify(a)} action={a} work={work} />
          ))}
        </div>
      ))}
      <p className="xpanel-from">From {providerName(panel.provider)}</p>
    </div>
  );
}

/** A link that leaves the view. */
export function Out({
  href,
  className,
  children,
}: {
  href: string;
  className?: string;
  children: ReactNode;
}) {
  return (
    <a
      className={className}
      href={href}
      target="_blank"
      rel="noopener noreferrer"
    >
      {children}
    </a>
  );
}

/** The errors a page met, above what it could still read. */
export function Problems() {
  const { view, stale } = usePage();
  const text = stale || view.error;
  if (!text) return null;
  return (
    <p className="callout tone-fail" role="alert">
      {text}
    </p>
  );
}
