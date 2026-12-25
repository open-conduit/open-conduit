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

/** A usage limit's reason, its time in the reader's own time zone. */
export function limitReason(
  h: { reason?: string; resets?: number },
  now: number,
): string {
  const said = h.reason ?? "";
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

/** That an agent is starting, and what is being done before it can. */
export function startingOn(turn: { doing?: string }): string {
  return `starting${turn.doing ? `: ${turn.doing}` : ""}`;
}

/** An extension's name: the last part of its provider. */
export function providerName(p: string): string {
  return p.slice(p.lastIndexOf("/") + 1) || p;
}
