// Where a flow's boxes and lines go, worked out from the flow alone. Boxes sit
// in the cells of one grid. Lines run only in the gaps between its rows and the
// gutters beside its columns, so none ever crosses a box, however tall the words
// make a row.

/** Heights and widths, in pixels. */
const TRACK = 9;
const LANE = 11;
const EDGE = 12;
const GUTTER = 24;
const WIDEST = 340;
/** A flow with many lines side by side is wider than the page before this. */
export const NARROWEST = 170;

export interface Placed {
  id: string;
  row: number;
  col: number;
}

/** A line's way through one gap between rows: in at x0, along y, out at x1. */
export interface Run {
  x0: number;
  x1: number;
  y: number;
  /** It ends at a box below. */
  into: boolean;
}

/** A line going down beside a row of boxes. */
export interface Lane {
  row: number;
  x: number;
}

export interface Layout {
  boxes: Placed[];
  rows: number;
  /** The width of each gutter, one to the left of each column. */
  gutters: number[];
  column: number;
  width: number;
  /** gaps[i] is the gap under row i. */
  gaps: { height: number; runs: Run[] }[];
  lanes: Lane[];
}

interface Link {
  from: string;
  to: string;
}

/** How many columns a width has room for. */
export const columnsIn = (width: number) =>
  width < 520 ? 1 : width < 800 ? 2 : 3;

/** ids are in an order that every link follows. */
export function layout(ids: string[], links: Link[], width: number): Layout {
  const known = new Set(ids);
  const next = new Map<string, string[]>(ids.map((id) => [id, []]));
  const before = new Map<string, string[]>(ids.map((id) => [id, []]));
  for (const l of links) {
    if (!known.has(l.from) || !known.has(l.to)) continue;
    next.get(l.from)!.push(l.to);
    before.get(l.to)!.push(l.from);
  }
  const boxes = place(ids, next, before, columnsIn(width));
  const at = new Map(boxes.map((b) => [b.id, b]));
  const rows = Math.max(0, ...boxes.map((b) => b.row + 1));
  const cols = Math.max(1, ...boxes.map((b) => b.col + 1));

  // A line to a row further down goes by the gutter beside its box. Those from
  // one box share a lane; others there at the same time have one each.
  const taken: { from: string; top: number; end: number; lane: number }[][] =
    Array.from({ length: cols }, () => []);
  const routes = ids.flatMap((from) =>
    next.get(from)!.map((to) => {
      const a = at.get(from)!;
      const b = at.get(to)!;
      if (b.row === a.row + 1) return { from, a, b, gutter: -1, lane: 0 };
      const gutter = a.col > b.col ? b.col + 1 : b.col;
      const there = taken[gutter]!;
      const [top, end] = [a.row, b.row - 1];
      const own = there.find((t) => t.from === from);
      let lane = own?.lane ?? 0;
      const busy = (n: number) =>
        there.some(
          (t) =>
            t.from !== from && t.lane === n && t.top <= end && top <= t.end,
        );
      while (busy(lane)) lane++;
      there.push({ from, top, end, lane });
      return { from, a, b, gutter, lane };
    }),
  );
  const gutters = taken.map((there, i) => {
    const lanes = Math.max(0, ...there.map((t) => t.lane + 1));
    return lanes
      ? Math.max(i ? GUTTER : 0, lanes * LANE + EDGE)
      : i
        ? GUTTER
        : 0;
  });
  const spare = width - gutters.reduce((sum, g) => sum + g, 0);
  const column = Math.max(
    NARROWEST,
    Math.min(
      cols === 1 && columnsIn(width) === 1 ? width : WIDEST,
      spare / cols,
    ),
  );
  const left: number[] = [];
  let x = 0;
  for (const g of gutters) {
    left.push(x);
    x += g + column;
  }
  const middle = (col: number) => left[col]! + gutters[col]! + column / 2;
  const laneX = (gutter: number, lane: number) =>
    left[gutter]! + EDGE / 2 + lane * LANE + 2;

  const lanes: Lane[] = [];
  const legs: { from: string; x0: number; x1: number; into: boolean }[][] =
    Array.from({ length: Math.max(0, rows - 1) }, () => []);
  for (const { from, a, b, gutter, lane } of routes) {
    if (gutter < 0) {
      legs[a.row]!.push({
        from,
        x0: middle(a.col),
        x1: middle(b.col),
        into: true,
      });
      continue;
    }
    const lx = laneX(gutter, lane);
    for (let row = a.row; row < b.row; row++) {
      legs[row]!.push({
        from,
        x0: row === a.row ? middle(a.col) : lx,
        x1: row === b.row - 1 ? middle(b.col) : lx,
        into: row === b.row - 1,
      });
      if (row > a.row && !lanes.some((l) => l.row === row && l.x === lx))
        lanes.push({ row, x: lx });
    }
  }
  const gaps = legs.map((all) => {
    const order = tracks(all);
    return {
      height: 26 + Math.max(0, order.length - 1) * TRACK,
      runs: all.map(({ from, x0, x1, into }) => ({
        x0,
        x1,
        into,
        y: 11 + Math.max(0, order.indexOf(from)) * TRACK,
      })),
    };
  });
  return { boxes, rows, gutters, column, width: x, gaps, lanes };
}

/** The boxes whose lines turn in a gap, from the top down. Where one line goes
 * down from the row above and another down to the row below at the same x, the
 * first turns above the second, so that they don't look like one. */
function tracks(legs: { from: string; x0: number; x1: number }[]): string[] {
  const turning = [
    ...new Set(legs.filter((l) => l.x0 !== l.x1).map((l) => l.from)),
  ];
  const above = (a: string, b: string) =>
    legs.some(
      (p) =>
        p.from === a &&
        p.x0 !== p.x1 &&
        legs.some((q) => q.from === b && q.x0 !== q.x1 && q.x1 === p.x0),
    );
  const out: string[] = [];
  while (turning.length) {
    const free = turning.findIndex(
      (b) => !turning.some((a) => a !== b && above(a, b)),
    );
    out.push(...turning.splice(Math.max(0, free), 1));
  }
  return out;
}

function place(
  ids: string[],
  next: Map<string, string[]>,
  before: Map<string, string[]>,
  room: number,
): Placed[] {
  // How much each box leads to.
  const leads = new Map<string, Set<string>>();
  for (const id of ids.toReversed()) {
    const all = new Set<string>();
    for (const n of next.get(id)!) {
      all.add(n);
      for (const m of leads.get(n) ?? []) all.add(m);
    }
    leads.set(id, all);
  }
  const size = (id: string) => leads.get(id)!.size;

  if (room === 1) {
    // One under the other: what leads nowhere first, so that the rest reads
    // straight down.
    const waits = new Map(ids.map((id) => [id, before.get(id)!.length]));
    const ready = ids.filter((id) => !waits.get(id)).toReversed();
    const out: Placed[] = [];
    while (ready.length) {
      const id = ready.pop()!;
      out.push({ id, row: out.length, col: 0 });
      const freed: string[] = [];
      for (const n of next.get(id)!) {
        waits.set(n, waits.get(n)! - 1);
        if (!waits.get(n)) freed.push(n);
      }
      ready.push(...freed.toSorted((a, b) => size(b) - size(a)));
    }
    return out;
  }

  // Each box is a row below the last of those that lead to it. The one that a
  // box leads to the most by is its heir and goes in the same column, so the
  // flow's main line is straight, with what it left behind to the right.
  const layer = new Map<string, number>();
  for (const id of ids)
    layer.set(
      id,
      Math.max(0, ...before.get(id)!.map((b) => layer.get(b)! + 1)),
    );
  const heir = new Map<string, string>();
  for (const id of ids) {
    const best = next
      .get(id)!
      .filter((n) => layer.get(n) === layer.get(id)! + 1 && !heir.has(n))
      .toSorted((a, b) => size(b) - size(a))[0];
    if (best) heir.set(best, id);
  }
  const col = new Map<string, number>();
  const out: Placed[] = [];
  let row = 0;
  for (let l = 0; ids.some((id) => layer.get(id) === l); l++) {
    const wants = (id: string) =>
      heir.has(id)
        ? col.get(heir.get(id)!)!
        : Math.max(0, ...before.get(id)!.map((b) => col.get(b)! + 1));
    const here = ids
      .filter((id) => layer.get(id) === l)
      .toSorted((a, b) => Number(heir.has(b)) - Number(heir.has(a)));
    const filled: Set<number>[] = [];
    for (const id of here) {
      let r = 0;
      while (filled[r] && filled[r]!.size >= room) r++;
      const used = (filled[r] ??= new Set());
      let c = Math.min(wants(id), room - 1);
      while (used.has(c)) c = (c + 1) % room;
      used.add(c);
      col.set(id, c);
      out.push({ id, row: row + r, col: c });
    }
    row += filled.length;
  }
  return out.toSorted((a, b) => a.row - b.row || a.col - b.col);
}
