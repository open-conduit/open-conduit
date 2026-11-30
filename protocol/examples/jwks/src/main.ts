// The package's command. Kept apart from verifier.ts so tests can build the
// extension without it taking over stdin and stdout.
//
//   jwks-extension [package-manifest | package-certification] [mode...]
//
// With no mode it is the verifier; fixtures.ts has the modes.
import { fixture } from "./fixtures.ts";

const args = process.argv.slice(2);
const packaging =
  args[0] === "package-manifest" || args[0] === "package-certification";
const ext = fixture(packaging ? args.slice(1) : args);
if (ext === undefined) {
  process.stderr.write(`jwks-extension: unknown mode ${args.join(" ")}\n`);
  process.exit(2);
}
void ext.main(packaging ? [args[0]!] : []);
