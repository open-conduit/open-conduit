// Where a flow's boxes and lines go, for flows of every shape.
import assert from "node:assert/strict";
import { test } from "node:test";
import { columnsIn, layout, NARROWEST } from "../src/flowlayout.ts";
import type { Layout } from "../src/flowlayout.ts";

type Links = { from: string; to: string }[];
const links = (...pairs: string[]): Links =>
  pairs.map((p) => ({ from: p[0]!, to: p[1]! }));

/** Checks what every layout must hold to. */
function sound(at: Layout, ids: string[], all: Links, width: number) {
  assert.equal(at.boxes.length, ids.length);
  assert.ok(
    at.width <= width + 0.01 || at.column === NARROWEST,
    `${at.width} in ${width}`,
  );
  const cells = new Set(at.boxes.map((b) => `${b.row} ${b.col}`));
  assert.equal(cells.size, ids.length, "two boxes share a cell");
  const box = new Map(at.boxes.map((b) => [b.id, b]));
  const left = (col: number) =>
    at.gutters.slice(0, col + 1).reduce((a, b) => a + b, 0) + col * at.column;
  for (const l of at.lanes)
    for (const b of at.boxes)
      if (b.row === l.row)
        assert.ok(
          l.x < left(b.col) || l.x > left(b.col) + at.column,
          `a line crosses ${b.id}`,
        );
  for (const { from, to } of all) {
    const [a, b] = [box.get(from)!, box.get(to)!];
    assert.ok(a.row < b.row, `${from} isn't above ${to}`);
    // Follow it down: out of one box, by a lane past each row between, into
    // the other.
    let xs = [left(a.col) + at.column / 2];
    for (let row = a.row; row < b.row; row++) {
      const last = row === b.row - 1;
      xs = at.gaps[row]!.runs.filter(
        (r) => xs.includes(r.x0) && r.into === last,
      )
        .map((r) => r.x1)
        .filter(
          (x) => last || at.lanes.some((l) => l.row === row + 1 && l.x === x),
        );
    }
    assert.ok(
      xs.includes(left(b.col) + at.column / 2),
      `no line from ${from} to ${to}`,
    );
  }
  for (const g of at.gaps)
    for (const r of g.runs)
      assert.ok(r.y > 0 && r.y < g.height, "a line turns outside its gap");
}

test("a flow's main line runs straight down, with what it left beside it", () => {
  const ids = [..."acbdefgh"];
  const all = links("ac", "ab", "cd", "de", "ef", "fg", "gh");
  const at = layout(ids, all, 840);
  sound(at, ids, all, 840);
  assert.deepEqual(
    at.boxes.map((b) => `${b.id}${b.row}${b.col}`),
    ["a00", "c10", "b11", "d20", "e30", "f40", "g50", "h60"],
  );
  assert.equal(at.lanes.length, 0);
});

test("on a phone what leads nowhere comes first, so the rest reads straight down", () => {
  const ids = [..."acbdefgh"];
  const all = links("ac", "ab", "cd", "de", "ef", "fg", "gh");
  const at = layout(ids, all, 330);
  sound(at, ids, all, 330);
  assert.equal(at.boxes.map((b) => b.id).join(""), "abcdefgh");
  assert.equal(at.lanes.length, 1);
});

test("a line that starts under a box never seems to join one that ends over it", () => {
  // a leads to the right and b to the left, so each turns under the other.
  const ids = [..."abcd"];
  const all = links("ad", "bc", "ac");
  const at = layout(ids, all, 840);
  sound(at, ids, all, 840);
});

test("no line crosses a box, whatever the flow", () => {
  let seed = 7;
  const random = (n: number) => {
    seed = (seed * 1103515245 + 12345) % 2147483648;
    return Math.floor((seed / 2147483648) * n);
  };
  for (let round = 0; round < 300; round++) {
    const ids = Array.from({ length: 2 + random(30) }, (_, i) => `n${i}`);
    const all: Links = [];
    for (let i = 1; i < ids.length; i++)
      for (let k = random(3); k >= 0; k--) {
        // Most follow from something recent, and some from long before.
        const from = ids[Math.max(0, i - 1 - random(random(4) ? 4 : i))]!;
        if (!all.some((l) => l.from === from && l.to === ids[i]))
          all.push({ from, to: ids[i]! });
      }
    for (const width of [300, 640, 860])
      sound(layout(ids, all, width), ids, all, width);
  }
});

test("a flow has as many columns as its width has room for", () => {
  assert.deepEqual([330, 640, 860].map(columnsIn), [1, 2, 3]);
  const ids = [..."abcdefg"];
  const all = links("ab", "ac", "ad", "ae", "af", "ag");
  for (const width of [330, 640, 860]) {
    const at = layout(ids, all, width);
    sound(at, ids, all, width);
    assert.ok(Math.max(...at.boxes.map((b) => b.col)) < columnsIn(width));
  }
});
