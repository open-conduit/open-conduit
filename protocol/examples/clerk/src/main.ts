// The package's command. Kept apart from clerk.ts so tests can build the
// extension without it taking over stdin and stdout.
//
//   clerk-extension [package-manifest | package-certification] [sloppy]
//
// With no mode it is the extension; sloppy is the negative control the
// integration tests start (fixtures.ts).
import { fixture } from "./fixtures.ts";

const args = process.argv.slice(2);
const packaging =
  args[0] === "package-manifest" || args[0] === "package-certification";
const ext = fixture(packaging ? args.slice(1) : args);
if (ext === undefined) {
  process.stderr.write(`clerk-extension: unknown mode ${args.join(" ")}\n`);
  process.exit(2);
}
void ext.main(packaging ? [args[0]!] : []);
