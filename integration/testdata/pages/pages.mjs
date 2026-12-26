#!/usr/bin/env node
// pagespkg (integration/state_pages_test.go) over the TypeScript SDK, run from
// its sources. It answers pagespkg.read as pagesPackage does in Go.
import {
  ProtocolError,
  extension,
  t,
} from "../../../sdk/typescript/src/index.ts";

const rowsOf = { "state.works": "works" };
const id = (row) => row.id ?? row.event.id;

/** Pages through a state read by hand, as next says or, unpaged, by count. */
async function follow(host, method, params, paged) {
  const pages = [];
  for (let from = {}; ; ) {
    const asked = { ...params, ...from, ...(paged ? { paged } : {}) };
    const out = await host.call(method, asked, t.any());
    const rows = paged ? out[rowsOf[method] ?? "events"] : out;
    pages.push({ ids: rows.map(id), bytes: JSON.stringify(out).length });
    const last = rows.at(-1);
    if (paged ? out.next === undefined : rows.length < (params.limit ?? 1000))
      return pages;
    if (method === "state.works")
      from = { cursor: paged ? out.next : { at: last.created_at, id: last.id } };
    else from = { after: paged ? out.next : last.sequence };
  }
}

async function read({ method, as, work, limit }, { host }) {
  const params = {
    ...(method === "state.work_events" ? { id: work } : {}),
    ...(limit ? { limit } : {}),
  };
  if (as !== "sdk")
    try {
      return { pages: await follow(host, method, params, as === "paged") };
    } catch (err) {
      if (!(err instanceof ProtocolError)) throw err;
      return { pages: [], refused: err.code };
    }
  const rows = {
    "state.events": () => host.events(0, limit),
    "state.work_events": () => host.workEvents(work, 0, limit),
    "state.works": () => host.queryWorks({ limit }),
  };
  return { pages: [{ ids: (await rows[method]()).map(id), bytes: 0 }] };
}

await extension("pagespkg", { version: "1.0.0", command: ["pagespkg-extension"] })
  .operation("pagespkg.read", {
    input: t.object({
      method: t.string(),
      as: t.string(),
      work: t.string(),
      limit: t.integer(),
    }),
    handler: read,
  })
  .main();
