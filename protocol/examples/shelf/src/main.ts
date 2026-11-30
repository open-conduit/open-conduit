// The package's command. Kept apart from destination.ts and store.ts so
// tests can build either without it taking over stdin and stdout.
//
//   shelf-extension [package-manifest | package-certification] [mode]
//   shelf-extension artifact-provider [mode]
//
// The first serves the backup destination as an extension; the second
// serves the artifact store, as storage.json's command and args name it:
//
//   "artifacts": {"backend": "shelf", "command": "/path/to/shelf-extension",
//                 "args": ["artifact-provider"], "location": "/srv/open-conduit/artifacts"}
import { serveArtifactStore } from "@open-conduit/sdk";
import { ArtifactProvider, build, store } from "./fixtures.ts";

const args = process.argv.slice(2);
const unknown = () => {
  process.stderr.write(`shelf-extension: unknown mode ${args.join(" ")}\n`);
  process.exit(2);
};
if (args[0] === ArtifactProvider) {
  const b = store(args.slice(1));
  if (b === undefined) unknown();
  else void serveArtifactStore(b);
} else {
  const packaging =
    args[0] === "package-manifest" || args[0] === "package-certification";
  const ext = build(packaging ? args.slice(1) : args);
  if (ext === undefined) unknown();
  else void ext.main(packaging ? [args[0]!] : []);
}
