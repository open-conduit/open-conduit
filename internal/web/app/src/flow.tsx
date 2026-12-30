// The flow a Work is part of: what it opened, what it waited for and what
// carried on after, as boxes with lines between them.
import { useLayoutEffect, useRef, useState } from "react";
import { layout } from "./flowlayout.ts";
import type { Run } from "./flowlayout.ts";
import { Inline, Mark } from "./parts.tsx";
import type { Flow as Data, FlowBox } from "./types.ts";
import { ago, count, long } from "./words.ts";

const marks: Record<string, string> = {
  finished: "completed",
  needs_person: "decision",
  open: "idle",
  opened: "idle",
};

const and = (parts: string[]) =>
  parts.length < 2
    ? (parts[0] ?? "")
    : `${parts.slice(0, -1).join(", ")} and ${parts.at(-1)}`;
const upper = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);

/** What a box is of: "site PR #21". */
function nameOf(b: FlowBox): string {
  if (b.hidden) return "Work in a project you can't open";
  if (b.erased) return "Erased Work";
  return [b.scope, b.ref].filter(Boolean).join(" ");
}

/** How a box stands and for how long, in a line. */
export function standing(b: FlowBox, now: number): string {
  const took = b.start && b.end ? long(b.end - b.start) : "";
  const since = b.start ? `, ${long(now - b.start)} so far` : "";
  const more = b.detail ? `: ${b.detail}` : "";
  switch (b.state) {
    case "finished":
      if (!b.words?.length) return `Finished${took && ` in ${took}`}`;
      return upper(and(b.words)) + (took && ` after ${took}`);
    case "failed":
      return `Failed${took && ` after ${took}`}`;
    case "cancelled":
      return `Cancelled${took && ` after ${took}`}`;
    case "running":
      return `Running${since}`;
    case "waiting":
      return `Waiting${b.detail ? ` for ${b.detail}` : ""}${since}`;
    case "needs_person":
      return `Needs a person${more}${since}`;
    case "queued":
      return `About to start${since}`;
    case "held":
      return `Held${more}${since}`;
    case "opened":
      return b.start ? `Opened ${ago(b.start, now)}` : "Opened";
    case "open":
      return `Open${since}`;
    default:
      return `Between runs${since}`;
  }
}

/** Why a box is there, in words. */
export function cause(b: FlowBox): string {
  if (b.stage > 1) {
    const after = (b.after ?? []).map((r) => r.text).filter(Boolean);
    if (after.length) return `Carried on after ${and(after as string[])}`;
    return b.state === "waiting" ? "" : "Carried on";
  }
  if (b.asked_by) return `Asked for by ${b.asked_by}`;
  return b.for_person ? "For a person" : "";
}

export function Flow({
  flow,
  work,
  now,
}: {
  flow: Data;
  work: string;
  now: number;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(700);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const fit = () => setWidth(el.clientWidth);
    fit();
    const seen = new ResizeObserver(fit);
    seen.observe(el);
    return () => seen.disconnect();
  }, []);
  const at = layout(
    flow.boxes.map((b) => b.id),
    flow.links,
    width,
  );
  const boxes = new Map(flow.boxes.map((b) => [b.id, b]));
  return (
    <div className="led">
      <div ref={ref}>
        <div
          className="led-grid"
          role="list"
          aria-label="What led to what"
          style={{
            gridTemplateColumns: at.gutters
              .map((g) => `${g}px ${at.column}px`)
              .join(" "),
          }}
        >
          {at.boxes.map(({ id, row, col }) => (
            <Box
              key={id}
              box={boxes.get(id)!}
              from={flow.links
                .filter((l) => l.to === id)
                .map((l) => nameOf(boxes.get(l.from)!))}
              work={work}
              now={now}
              style={{ gridRow: row * 2 + 1, gridColumn: col * 2 + 2 }}
            />
          ))}
          {at.lanes.map((l) => (
            <svg
              key={`${l.row} ${l.x}`}
              className="led-lines led-lane"
              aria-hidden="true"
              // Placed absolutely, it would run on to the last row without an end.
              style={{ gridRow: `${l.row * 2 + 1} / ${l.row * 2 + 2}` }}
            >
              <line x1={l.x} x2={l.x} y1="0" y2="100%" />
            </svg>
          ))}
          {at.gaps.map((g, row) => (
            <svg
              key={row}
              className="led-lines"
              aria-hidden="true"
              width={at.width}
              height={g.height}
              style={{ gridRow: row * 2 + 2 }}
            >
              {g.runs.map((r, i) => (
                <g key={i}>
                  <path d={line(r, g.height)} />
                  {r.into && (
                    <path
                      className="led-tip"
                      d={`M${r.x1 - 4} ${g.height - 6}h8l-4 6Z`}
                    />
                  )}
                </g>
              ))}
            </svg>
          ))}
        </div>
      </div>
      {!!flow.left_out && (
        <p className="led-more muted">
          At least {count(flow.left_out, "more thing")} came of this than{" "}
          {flow.left_out === 1 ? "is" : "are"} shown here.
        </p>
      )}
    </div>
  );
}

/** A line through a gap, its corners rounded. */
function line({ x0, x1, y, into }: Run, height: number): string {
  const end = into ? height - 5 : height;
  if (Math.abs(x0 - x1) < 1) return `M${x0} 0V${end}`;
  const r = Math.min(5, Math.abs(x1 - x0) / 2);
  const s = x1 > x0 ? r : -r;
  return `M${x0} 0V${y - r}Q${x0} ${y} ${x0 + s} ${y}H${x1 - s}Q${x1} ${y} ${x1} ${y + r}V${end}`;
}

function Box({
  box: b,
  from,
  work,
  now,
  style,
}: {
  box: FlowBox;
  from: string[];
  work: string;
  now: number;
  style: React.CSSProperties;
}) {
  const id = b.works?.[0];
  const item = b.links?.[0];
  const title = <Inline text={b.title || nameOf(b)} />;
  const href = id ? `/work?id=${encodeURIComponent(id)}` : item?.url;
  const why = cause(b);
  return (
    <div
      role="listitem"
      className={`led-box${b.here ? " is-here" : ""}${b.hidden || b.erased ? " is-shut" : ""}`}
      style={style}
    >
      <p className="led-of">
        {id && item && b.title ? (
          <a href={item.url}>{nameOf(b)}</a>
        ) : (
          <span>{b.title || b.hidden || b.erased ? nameOf(b) : ""}</span>
        )}
        {b.here && <b>This Work</b>}
      </p>
      {b.title || !(b.hidden || b.erased) ? (
        <p className="led-title">
          {href && !(b.here && id === work) ? (
            <a href={href}>{title}</a>
          ) : (
            title
          )}
        </p>
      ) : null}
      {why && <p className="led-why">{why}</p>}
      <p className="led-state">
        <Mark kind={marks[b.state] ?? b.state} />
        <span>{standing(b, now)}</span>
      </p>
      {from.length > 0 && (
        <p className="sr-only">Follows from {and([...new Set(from)])}.</p>
      )}
    </div>
  );
}
