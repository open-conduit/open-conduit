// How the pages write times, durations and counts.

const MIN = 60_000;

/** A duration as its largest unit that matters: 45s, 6m, 1h 31m, 14h, 12d. */
export function long(ms: number): string {
  if (ms < MIN) return `${Math.max(0, Math.round(ms / 1000))}s`;
  const m = Math.round(ms / MIN);
  if (m < 60) return `${m}m`;
  if (m < 600) return `${Math.floor(m / 60)}h${m % 60 ? ` ${m % 60}m` : ""}`;
  if (m < 2880) return `${Math.round(m / 60)}h`;
  return `${Math.round(m / 1440)}d`;
}

export function ago(t: number, now: number): string {
  return now - t < MIN ? "just now" : `${long(now - t)} ago`;
}

/** A time of day here, with the date when it isn't today. */
export function clock(t: number, now: number): string {
  if (!t) return "";
  const d = new Date(t);
  const hm = d.toLocaleTimeString("en-GB", {
    hour: "2-digit",
    minute: "2-digit",
  });
  if (d.toDateString() === new Date(now).toDateString()) return hm;
  return `${d.toLocaleDateString("en-GB", { day: "numeric", month: "short" })}, ${hm}`;
}

/** Why Work that goes on by itself is held, in the reader's own time zone. */
export function heldReason(
  h: { reason?: string; resets?: number; next?: number; waits?: string },
  now: number,
): string {
  if (h.waits)
    return `waiting for ${h.waits}.${h.next ? ` It's tried again at ${clock(h.next, now)}.` : ""}`;
  const said = h.reason ?? "";
  if (h.next)
    return said.replace(
      /Next try at [^.]+\./,
      `Next try at ${clock(h.next, now)}.`,
    );
  return h.resets
    ? said.replace(/ until [^.]+\./, ` until ${clock(h.resets, now)}.`)
    : said;
}

/** How much of the time open an agent ran. */
export function share(ran: number, open: number): string {
  if (ran <= 0 || open <= 0) return "0%";
  const p = Math.min(100, (ran / open) * 100);
  return p < 1 ? "<1%" : `${Math.round(p)}%`;
}

/** A duration that reads in a sentence: 60s, 1h 31m, 11 days. */
export function spell(ms: number): string {
  const m = Math.round(ms / MIN);
  return m < 2880 ? long(ms) : count(Math.round(m / 1440), "day");
}

export function count(n: number, one: string): string {
  return `${n.toLocaleString("en-GB")} ${one}${n === 1 ? "" : "s"}`;
}

/** How much Work is open and how much has finished, leaving out a zero. */
export function tally(open: number, finished: number): string {
  const n = (x: number) => x.toLocaleString("en-GB");
  const parts = [];
  if (open) parts.push(`${n(open)} ${open === 1 ? "is" : "are"} open`);
  if (finished)
    parts.push(`${n(finished)} ${finished === 1 ? "has" : "have"} finished`);
  return parts.length ? `${parts.join(" and ")}.` : "";
}

/** Which Work could not be read, by the list's word for it, if any. */
export function unreadWork(which?: string): string {
  if (!which) return "";
  const what =
    which === "open"
      ? "Open Work"
      : which === "finished"
        ? "Finished Work"
        : "Work";
  return `${what} could not be read`;
}

/** That none of n Work items is in a state, named as the list's tabs are. */
export function missed(n: number, state: string): string {
  const one = n === 1;
  if (state === "needs you")
    return one ? "it doesn't need you" : "none need you";
  if (state === "finished")
    return one ? "it hasn't finished" : "none have finished";
  return one ? `it isn't ${state}` : `none are ${state}`;
}

/** That an agent is starting, and what is being done before it can. */
export function startingOn(turn: { doing?: string }): string {
  return `starting${turn.doing ? `: ${turn.doing}` : ""}`;
}

/** An extension's name: the last part of its provider. */
export function providerName(p: string): string {
  return p.slice(p.lastIndexOf("/") + 1) || p;
}
