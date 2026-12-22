import { WorkList } from "./list.tsx";
import { NeedsYou } from "./needs.tsx";
import { PageContext, useView } from "./page.ts";
import { Head, Problems } from "./parts.tsx";
import type { View } from "./types.ts";
import { WorkPage } from "./work.tsx";

export function App({ first }: { first: View }) {
  const page = useView(first);
  return (
    <PageContext value={page}>
      <Shown view={page.view} />
    </PageContext>
  );
}

function Shown({ view }: { view: View }) {
  if (view.list) return <WorkList list={view.list} />;
  if (view.needs) return <NeedsYou needs={view.needs} />;
  if (view.work) return <WorkPage work={view.work} />;
  return (
    <div className="page">
      <Head
        title={
          view.missing?.not_found ? "No such Work" : "Work could not be read"
        }
        sub={
          view.missing?.not_found
            ? `${view.missing.id} may belong to another daemon, or retention removed it.`
            : undefined
        }
      />
      <Problems />
      <a className="btn" href="/">
        View Work
      </a>
    </div>
  );
}
